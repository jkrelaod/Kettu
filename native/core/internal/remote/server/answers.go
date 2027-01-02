package server

import (
	"context"
	"errors"
	"io"
	"sync"

	"github.com/kettuai/kettu/native/core/internal/disk"
	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/channel"
	"github.com/kettuai/kettu/native/core/internal/remote/outbox"
	"github.com/kettuai/kettu/native/core/internal/remote/port"
	"github.com/kettuai/kettu/native/core/internal/remote/protocol"
	"github.com/kettuai/kettu/native/core/internal/remote/rpc"
	"github.com/kettuai/kettu/native/core/internal/remote/transfer"
)

// streamedOver is how long an answer is that goes as bytes, to a device that takes those. Small messages
// then pass between its parts.
const streamedOver = 64 << 10

// hear passes on what the agent host sends until its port is closed, and the session ends with it.
func (s *session) hear() {
	for {
		got, err := s.agent.Read()
		if err != nil {
			break
		}
		s.heard(got)
	}
	s.close(protocol.Unavailable)
}

func (s *session) heard(got port.Message) {
	m := read(got.Text)
	switch {
	case m.kind == "event":
		s.mu.Lock()
		s.titles.event(m.event)
		s.mu.Unlock()
		s.pages.Observe(m.event)
		s.pass(m)
	case m.isAnswer() && m.hasID:
		if m.id < 0 {
			s.answered(m)
			return
		}
		s.noteAnswer(m)
		switch {
		case len(got.Parts) > 0:
			s.passParts(m, got.Parts)
		case m.kind == "response" && len(m.result) > streamedOver && s.streams.Load():
			s.passLong(m)
		default:
			s.pass(m)
		}
	default:
		s.pass(m)
	}
}

// ask asks the agent host for what the session needs itself, under an id that no request of a device has.
func (s *session) ask(ctx context.Context, method string, params any) (js.Value, *rpc.Error) {
	answer := make(chan message, 1)
	s.mu.Lock()
	s.lastAsked--
	id := s.lastAsked
	s.asked[id] = answer
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.asked, id)
	}()
	s.agent.Send(js.Value(js.Stringify(struct {
		Type   string `json:"type"`
		ID     int64  `json:"id"`
		Method string `json:"method"`
		Params any    `json:"params"`
	}{"request", id, method, params})))
	var failed *rpc.Error
	select {
	case m := <-answer:
		if m.kind == "response" {
			return m.result, nil
		}
		failed = rpc.ErrorOf(m.text.Fields("error")[0])
	case <-ctx.Done():
	case <-s.ctx.Done():
	}
	if failed == nil {
		failed = s.server.Texts.Error("internal", "remote.connectionEnded")
	}
	return nil, failed
}

// answered gives an answer to whoever of the session asked for it.
func (s *session) answered(m message) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if answer := s.asked[m.id]; answer != nil {
		delete(s.asked, m.id)
		answer <- m
	}
}

// noteAnswer reads what an answer says of sessions, and notes what the device did with one.
func (s *session) noteAnswer(m message) {
	s.mu.Lock()
	s.titles.answered(m)
	note, ok := s.noted[m.id]
	delete(s.noted, m.id)
	s.mu.Unlock()
	if !ok || m.kind != "response" {
		return
	}
	if note.session == "" {
		// That of a new session is in the answer.
		fields := m.result.Fields("id", "title")
		note.session, _ = fields[0].String()
		note.title = titleOf(fields[1])
	}
	if note.session != "" {
		s.server.Activity.NoteSession(s.device, note.kind, note.session, note.title)
	}
}

// pass sends the device a message as another host wrote it.
func (s *session) pass(m message) {
	var trace outbox.Trace
	var err error
	if m.isAnswer() && m.hasID {
		trace = s.trace(m.id)
		if m.kind == "error" {
			trace.Error, _ = m.text.Fields("error")[0].Fields("code")[0].String()
		}
		err = s.outbox.Pass(m.text, m.result, trace)
	} else {
		err = s.outbox.Send(m.text)
	}
	s.isTooLong(err, m.id, m.isAnswer() && m.hasID, trace)
}

// answer sends what a request gave that was not passed on.
func (s *session) answer(id int64, result js.Value) {
	trace := s.trace(id)
	s.isTooLong(s.outbox.Answer(id, result, trace), id, true, trace)
}

// isTooLong has the device hear at least that a request failed whose answer no channel carries.
func (s *session) isTooLong(err error, id int64, isAnswer bool, trace outbox.Trace) {
	if !errors.Is(err, outbox.ErrTooLong) {
		return
	}
	s.server.Log("warn", "A message for device "+s.device+" could not be sent: "+err.Error())
	if isAnswer {
		s.outbox.Fail(id, s.server.Texts.Error("internal", "remote.answerTooLong"), trace)
	}
}

// passParts sends an answer that holds binary values: a stream in place of each, and then their bytes.
func (s *session) passParts(m message, parts []port.Part) {
	downloads := make([]*download, 0, len(parts))
	got := port.Message{Text: m.text, Parts: parts}
	m = read(got.Filled(func(part port.Part) js.Value {
		d := s.downloads.begin(s.ctx, int64(len(part.Data)), &memory{part.Data})
		downloads = append(downloads, d)
		return js.Value(js.Stringify(streamed{d.stream, d.size}))
	}))
	s.pass(m)
	for _, d := range downloads {
		go s.sendStream(d)
	}
}

// streamed is a binary value as the device gets it: the stream that has its bytes.
type streamed struct {
	Stream uint32 `json:"$stream"`
	Size   int64  `json:"size"`
}

// passLong sends a long answer as the bytes of its JSON, compressed when that makes it shorter.
func (s *session) passLong(m message) {
	result, encoding := channel.WholeCharacters(m.result), ""
	trace := s.trace(m.id)
	if len(result) > channel.MaxMessage {
		s.isTooLong(outbox.ErrTooLong, m.id, true, trace)
		return
	}
	if short := channel.Deflated(result); len(short) < len(result) {
		result, encoding = short, "deflate"
	}
	d := s.downloads.begin(s.ctx, int64(len(result)), &memory{result})
	s.outbox.AnswerStream(m.id, d.stream, len(result), encoding, trace)
	go s.sendStream(d)
}

// downloads are the streams of bytes to the device, whose ids are even and grow.
type downloads struct {
	// most is how many bytes of streams may be on their way.
	most int

	mu   sync.Mutex
	last uint32
	open map[uint32]context.CancelFunc
}

// download is one of them. It ends with its session, or when the device wants no more of it.
type download struct {
	of     *downloads
	ctx    context.Context
	stream uint32
	// size is how long it is, or -1 for what ends where it ends.
	size int64
	data source
}

// source gives the bytes of a download.
type source interface {
	// next is the next part, of this length unless less is left; io.EOF comes after the last. Its memory
	// is not used again.
	next(length int) ([]byte, error)
	Close() error
}

// memory is a source that is there already.
type memory struct{ left []byte }

func (m *memory) next(length int) ([]byte, error) {
	if len(m.left) == 0 {
		return nil, io.EOF
	}
	part := m.left[:min(len(m.left), length)]
	m.left = m.left[len(part):]
	return part, nil
}

func (m *memory) Close() error { return nil }

// begin opens a stream to the device. The message that names it has to go before its bytes do.
func (d *downloads) begin(ctx context.Context, size int64, data source) *download {
	ctx, cancel := context.WithCancel(ctx)
	d.mu.Lock()
	defer d.mu.Unlock()
	d.last += 2
	if d.open == nil {
		d.open = map[uint32]context.CancelFunc{}
	}
	d.open[d.last] = cancel
	return &download{of: d, ctx: ctx, stream: d.last, size: size, data: data}
}

// cancel ends a stream that the device wants no more of.
func (d *downloads) cancel(stream uint32) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if cancel := d.open[stream]; cancel != nil {
		cancel()
	}
}

// errShort is for a file that got shorter while it was read.
var errShort = errors.New("the file ended early")

// sendStream sends the bytes of a stream, each part once the device took most of those before.
func (s *session) sendStream(d *download) {
	defer func() {
		d.data.Close()
		d.of.mu.Lock()
		defer d.of.mu.Unlock()
		d.of.open[d.stream]()
		delete(d.of.open, d.stream)
	}()
	sent := int64(0)
	for d.ctx.Err() == nil {
		part, err := d.data.next(channel.BytesPerFrame)
		if err == nil {
			err = s.outbox.SendBytes(d.ctx, d.stream, part, d.of.most)
			if sent += int64(len(part)); err == nil {
				continue
			}
			return // The device wants no more, or the session is over.
		}
		if err == io.EOF && d.size >= 0 && sent < d.size {
			err = errShort
		}
		if d.ctx.Err() != nil {
			return
		}
		if err == io.EOF {
			s.outbox.EndStream(d.stream, nil)
			return
		}
		why := s.server.Texts.Error("internal", "remote.bytesUnreadable")
		if err == errShort {
			why = s.server.Texts.Error("internal", "remote.fileShort", "size", d.size)
		} else if transfer.Grew(err) {
			why = s.server.Texts.Error("internal", "remote.archiveFileGrew")
		} else if code := disk.Code(err); code != "" {
			why.Log += " (" + code + ")" // The error itself would name the file.
		}
		s.server.Log("warn", "Device "+s.device+"'s download failed: "+why.Log)
		s.outbox.EndStream(d.stream, why)
		return
	}
}

const (
	// onTheWay is how many bytes of streams may wait for a device that says what it got, and
	// unconfirmed for one that does not.
	onTheWay    = 4 << 20
	unconfirmed = 256 << 10
)

func mostOnTheWay(version int) int {
	if version >= protocol.Resume {
		return onTheWay
	}
	return unconfirmed
}
