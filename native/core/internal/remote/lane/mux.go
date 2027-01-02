package lane

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/channel"
	"github.com/kettuai/kettu/native/core/internal/remote/rpc"
)

const (
	openTimeout = 15 * time.Second
	// maxAnswers is how many answers may wait for a connection that takes nothing. A side that
	// asks for more without reading any is not one of ours.
	maxAnswers = 1024
	// keep is the longest buffer a stream holds on to while nothing waits in it.
	keep = 256 << 10
)

// Channel sends what a lane writes, and blocks while the connection takes nothing.
type Channel interface {
	SendText(value []byte, priority channel.Priority) error
	SendBytes(stream uint32, data []byte) error
}

// Options are what a lane is made with.
type Options struct {
	Channel Channel
	// Initiator is set on the device's side, whose streams have odd ids.
	Initiator bool
	// Incoming takes the streams the other side opens, each in a goroutine of its own. One it
	// neither accepted nor refused when it returns is refused.
	Incoming func(*Incoming)
	// Count hears how many streams there are whenever that changes. It must not block.
	Count func(streams int)
	// Invalid hears of each message that is not understood.
	Invalid func(Invalid)
	// Failed is called when the connection is of no use any more.
	Failed func(error)
	// Window and MaxStreams are those of this package unless a test sets them.
	Window, MaxStreams int
}

// Mux is the lane on one connection.
type Mux struct {
	Options

	mu       sync.Mutex
	closed   *rpc.Error
	next     uint64
	streams  map[uint32]*Stream
	opening  map[uint32]*Opening
	incoming map[uint32]*Incoming
	// answers wait for their turn: whoever reads the connection must never wait to write to it.
	answers   [][]byte
	answering bool
}

// Opening is a stream the other side has not answered yet.
type Opening struct {
	stream *Stream
	done   chan error
}

// New begins a lane.
func New(options Options) *Mux {
	if options.Window == 0 {
		options.Window = DefaultWindow
	}
	if options.MaxStreams == 0 {
		options.MaxStreams = MaxStreams
	}
	m := &Mux{Options: options, next: 2, streams: map[uint32]*Stream{}, opening: map[uint32]*Opening{}, incoming: map[uint32]*Incoming{}}
	if options.Initiator {
		m.next = 1
	}
	return m
}

// Incoming is a stream the other side asks for.
type Incoming struct {
	Target Target
	Meta   js.Object

	mux       *Mux
	id        uint32
	credit    int
	settled   bool
	cancelled *rpc.Error
}

// Handle takes a message of the connection, which is read on once it returns.
func (m *Mux) Handle(message channel.Message) {
	if message.Text == nil {
		m.bytes(message.Stream, message.Data)
		return
	}
	parsed, invalid := parse(message.Text)
	if invalid != nil {
		m.invalid(*invalid)
		return
	}
	switch parsed.Type {
	case "lane.open":
		m.open(parsed)
	case "lane.ack":
		m.ack(parsed)
	case "lane.credit":
		m.credit(parsed.Stream, parsed.Credit)
	case "stream.end":
		m.end(parsed.Stream)
	case "stream.cancel":
		m.cancel(parsed.Stream, parsed.Error)
	}
}

// Open asks the other side for a stream and waits until it has accepted it.
func (m *Mux) Open(ctx context.Context, target Target, meta js.Value) (*Stream, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, openTimeout, &rpc.Error{Code: "timeout", Message: "Timed out waiting for lane.ack"})
	defer cancel()
	m.mu.Lock()
	if err := m.full(); err != nil {
		m.mu.Unlock()
		return nil, err
	}
	if m.next > maxStream {
		m.mu.Unlock()
		return nil, &rpc.Error{Code: "unavailable", Message: "Data lane stream ids exhausted"}
	}
	stream := m.stream(uint32(m.next), target, meta.Object(), 0)
	m.next += 2
	waiting := &Opening{stream: stream, done: make(chan error, 1)}
	m.opening[stream.ID] = waiting
	m.count()
	m.mu.Unlock()

	err := m.send(message{Type: "lane.open", Stream: stream.ID, Target: &target, Window: m.Window, Meta: meta})
	if err == nil {
		select {
		case err = <-waiting.done:
			if err == nil {
				return stream, nil
			}
			return nil, err
		case <-ctx.Done():
			err = context.Cause(ctx)
		}
	}
	m.mu.Lock()
	_, waits := m.opening[stream.ID]
	delete(m.opening, stream.ID)
	m.count()
	m.mu.Unlock()
	if !waits { // It was answered meanwhile.
		stream.Cancel(nil)
		return nil, err
	}
	late, _ := errors.AsType[*rpc.Error](err)
	m.send(message{Type: "stream.cancel", Stream: stream.ID, Error: late})
	return nil, err
}

// Close ends every stream with this error.
func (m *Mux) Close(err *rpc.Error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed != nil {
		return
	}
	m.closed = err
	for _, waiting := range m.opening {
		waiting.done <- err
	}
	for _, request := range m.incoming {
		request.cancelled = err
	}
	clear(m.opening)
	clear(m.incoming)
	for _, stream := range m.streams {
		stream.finish(err, false)
	}
	m.count()
}

// full is why there can be no further stream, or nil.
func (m *Mux) full() *rpc.Error {
	if m.closed != nil {
		return m.closed
	}
	if len(m.streams)+len(m.opening)+len(m.incoming) >= m.MaxStreams {
		return &rpc.Error{Code: "busy", Message: "Data lane reached maximum concurrent streams"}
	}
	return nil
}

func (m *Mux) count() {
	if m.Count != nil {
		m.Count(len(m.streams) + len(m.opening) + len(m.incoming))
	}
}

func (m *Mux) send(message message) error {
	err := m.Channel.SendText(message.text(), channel.Normal)
	if err != nil && m.Failed != nil {
		m.Failed(err)
	}
	return err
}

// answer sends a message for the goroutine that reads the connection, which holds the lock.
func (m *Mux) answer(message message) {
	if len(m.answers) >= maxAnswers {
		if m.Failed != nil {
			go m.Failed(errors.New("the other side of a data lane reads no answers"))
		}
		return
	}
	m.answers = append(m.answers, message.text())
	if m.answering {
		return
	}
	m.answering = true
	go func() {
		for {
			m.mu.Lock()
			if len(m.answers) == 0 {
				m.answers, m.answering = nil, false
				m.mu.Unlock()
				return
			}
			next := m.answers[0]
			m.answers = m.answers[1:]
			m.mu.Unlock()
			if err := m.Channel.SendText(next, channel.Normal); err != nil && m.Failed != nil {
				m.Failed(err)
			}
		}
	}()
}

func refused(stream uint32, code, text string) message {
	no := false
	return message{Type: "lane.ack", Stream: stream, OK: &no, Error: &rpc.Error{Code: code, Message: text}}
}

// theirs tells whether the id is a new one that the other side may choose.
func (m *Mux) theirs(id uint32) bool {
	return (id%2 == 0) == m.Initiator && m.streams[id] == nil && m.opening[id] == nil && m.incoming[id] == nil
}

func (m *Mux) invalid(why Invalid) {
	m.mu.Lock()
	if m.closed == nil && why.stream != 0 && m.theirs(why.stream) {
		why.Answered = true
		m.answer(refused(why.stream, "unsupported", why.unsupported()))
	}
	m.mu.Unlock()
	if m.Invalid != nil {
		m.Invalid(why)
	}
}

func (m *Mux) open(asked message) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed != nil {
		return
	}
	if !m.theirs(asked.Stream) {
		m.answer(refused(asked.Stream, "invalid_params", fmt.Sprintf("Invalid or duplicate stream id %d", asked.Stream)))
		return
	}
	if err := m.full(); err != nil {
		m.answer(refused(asked.Stream, err.Code, err.Message))
		return
	}
	if m.Incoming == nil {
		m.answer(refused(asked.Stream, "unavailable", "No handler registered for incoming data streams"))
		return
	}
	// The message lies in the connection's memory, which the next one is read into.
	request := &Incoming{Target: *asked.Target, Meta: js.ParseObject(asked.Meta), mux: m, id: asked.Stream, credit: asked.Window}
	m.incoming[request.id] = request
	m.count()
	go func() {
		m.Incoming(request)
		request.Reject(&rpc.Error{Code: "unavailable", Message: "Incoming stream was not accepted"})
	}()
}

// Accept opens the stream and tells the other side. The stream is closed already when the other
// side gave it up meanwhile.
func (i *Incoming) Accept() *Stream {
	m := i.mux
	m.mu.Lock()
	stream := m.stream(i.id, i.Target, i.Meta, i.credit)
	i.settled = true
	if i.cancelled != nil {
		stream.finish(i.cancelled, false)
		m.mu.Unlock()
		return stream
	}
	delete(m.incoming, i.id)
	m.streams[i.id] = stream
	m.count()
	m.mu.Unlock()
	yes := true
	m.send(message{Type: "lane.ack", Stream: i.id, OK: &yes, Window: m.Window})
	return stream
}

// Reject refuses the stream, unless it was settled before.
func (i *Incoming) Reject(err *rpc.Error) {
	m := i.mux
	m.mu.Lock()
	if i.settled || i.cancelled != nil {
		i.settled = true
		m.mu.Unlock()
		return
	}
	i.settled = true
	delete(m.incoming, i.id)
	m.count()
	m.mu.Unlock()
	no := false
	m.send(message{Type: "lane.ack", Stream: i.id, OK: &no, Error: err})
}

func (m *Mux) ack(message message) {
	m.mu.Lock()
	defer m.mu.Unlock()
	waiting := m.opening[message.Stream]
	if waiting == nil {
		return
	}
	delete(m.opening, message.Stream)
	if *message.OK {
		waiting.stream.credit = message.Window
		m.streams[message.Stream] = waiting.stream
		waiting.done <- nil
	} else {
		err := message.Error
		if err == nil {
			err = &rpc.Error{Code: "unavailable", Message: fmt.Sprintf("Stream %d rejected", message.Stream)}
		}
		waiting.done <- owned(err)
	}
	m.count()
}

func (m *Mux) credit(id uint32, bytes int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	stream := m.streams[id]
	if stream == nil {
		return
	}
	if stream.credit+bytes > MaxWindow {
		stream.violated("Peer granted credit exceeding maximum window")
		return
	}
	stream.credit += bytes
	stream.writable.Broadcast()
}

func (m *Mux) bytes(id uint32, data []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	stream := m.streams[id]
	switch {
	case stream == nil: // It was given up a moment ago.
	case stream.remoteEnded:
		stream.violated("Received bytes after stream.end")
	case stream.inFlight+len(data) > m.Window:
		stream.violated("Peer exceeded receive window")
	default:
		stream.inFlight += len(data)
		if stream.read > len(stream.pending)/2 {
			stream.pending = stream.pending[:copy(stream.pending, stream.pending[stream.read:])]
			stream.read = 0
		}
		stream.pending = append(stream.pending, data...)
		stream.readable.Broadcast()
	}
}

func (m *Mux) end(id uint32) {
	m.mu.Lock()
	defer m.mu.Unlock()
	stream := m.streams[id]
	if stream == nil || stream.remoteEnded {
		return
	}
	stream.remoteEnded = true
	stream.readable.Broadcast()
	if stream.endSent {
		stream.finish(nil, true)
	}
}

func (m *Mux) cancel(id uint32, err *rpc.Error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err == nil {
		err = &rpc.Error{Code: "unavailable", Message: fmt.Sprintf("Stream %d cancelled", id)}
	}
	err = owned(err)
	if stream := m.streams[id]; stream != nil {
		stream.finish(err, false)
	} else if waiting := m.opening[id]; waiting != nil {
		delete(m.opening, id)
		waiting.done <- err
		m.count()
	} else if request := m.incoming[id]; request != nil {
		delete(m.incoming, id)
		request.cancelled = err
		m.count()
	}
}

// owned is an error that outlives the message it came in.
func owned(err *rpc.Error) *rpc.Error {
	own := *err
	own.Data = append(js.Value(nil), err.Data...)
	return &own
}

// Stream is one two-way stream. One goroutine reads and any number write.
type Stream struct {
	ID     uint32
	Target Target
	Meta   js.Object

	mux     *Mux
	writing sync.Mutex // Held for a whole Write, so that two do not mix.

	// The rest is under the lane's lock.
	readable, writable sync.Cond
	// credit is what the other side still takes.
	credit int
	// inFlight is what came since this side last gave credit, and consumed what of it was read.
	inFlight, consumed int
	pending            []byte
	read               int
	ended              bool // This side writes no more,
	endSent            bool // and the other knows.
	remoteEnded        bool
	closed             bool
	err                *rpc.Error
	done               chan struct{}
}

func (m *Mux) stream(id uint32, target Target, meta js.Object, credit int) *Stream {
	s := &Stream{ID: id, Target: target, Meta: meta, mux: m, credit: credit, done: make(chan struct{})}
	s.readable.L, s.writable.L = &m.mu, &m.mu
	return s
}

// Done is closed once the stream has ended on both sides or was given up.
func (s *Stream) Done() <-chan struct{} { return s.done }

// Err is why the stream was given up, nil while it goes on and after it ended as it should.
func (s *Stream) Err() error {
	s.mux.mu.Lock()
	defer s.mux.mu.Unlock()
	if s.err == nil {
		return nil
	}
	return s.err
}

// Read waits for bytes of the other side, which may send more once they are read. It gives io.EOF
// behind the last.
func (s *Stream) Read(into []byte) (int, error) {
	m := s.mux
	m.mu.Lock()
	for s.read == len(s.pending) && !s.remoteEnded && !s.closed && len(into) > 0 {
		s.readable.Wait()
	}
	n := copy(into, s.pending[s.read:])
	s.read += n
	if s.read == len(s.pending) {
		s.read = 0
		if s.pending = s.pending[:0]; cap(s.pending) > keep {
			s.pending = nil
		}
	}
	if n == 0 && len(into) > 0 {
		defer m.mu.Unlock()
		if s.err != nil {
			return 0, s.err
		}
		return 0, io.EOF
	}
	s.consumed += n
	credit := 0
	if s.consumed >= max(1, m.Window/4) && !s.remoteEnded && !s.closed {
		credit = s.consumed
		s.inFlight -= credit
		s.consumed = 0
	}
	m.mu.Unlock()
	if credit > 0 {
		m.send(message{Type: "lane.credit", Stream: s.ID, Credit: credit})
	}
	return n, nil
}

// Write sends the bytes as the other side takes them, and returns once all are on their way.
func (s *Stream) Write(data []byte) (written int, err error) {
	s.writing.Lock()
	defer s.writing.Unlock()
	m := s.mux
	for len(data) > 0 {
		m.mu.Lock()
		for s.credit == 0 && !s.closed && !s.ended {
			s.writable.Wait()
		}
		if s.closed || s.ended {
			defer m.mu.Unlock()
			if s.err != nil {
				return written, s.err
			}
			return written, io.ErrClosedPipe
		}
		n := min(len(data), s.credit, channel.BytesPerFrame)
		s.credit -= n
		m.mu.Unlock()
		if err := m.Channel.SendBytes(s.ID, data[:n]); err != nil {
			if m.Failed != nil {
				m.Failed(err)
			}
			return written, err
		}
		written += n
		data = data[n:]
	}
	return written, nil
}

// CloseWrite tells the other side that nothing more comes, behind what was written. It may still
// send.
func (s *Stream) CloseWrite() error {
	s.writing.Lock()
	defer s.writing.Unlock()
	m := s.mux
	m.mu.Lock()
	if s.closed || s.ended {
		m.mu.Unlock()
		return nil
	}
	s.ended = true
	m.mu.Unlock()
	err := m.send(message{Type: "stream.end", Stream: s.ID})
	m.mu.Lock()
	defer m.mu.Unlock()
	if err != nil {
		s.finish(&rpc.Error{Code: "unavailable", Message: err.Error()}, false)
		return err
	}
	s.endSent = true
	if s.remoteEnded {
		s.finish(nil, true)
	}
	return nil
}

// Cancel gives the stream up on both sides, which drops what was not read yet.
func (s *Stream) Cancel(err *rpc.Error) {
	m := s.mux
	m.mu.Lock()
	closed := s.closed
	s.finish(err, false)
	s.pending, s.read = nil, 0
	m.mu.Unlock()
	if !closed {
		m.send(message{Type: "stream.cancel", Stream: s.ID, Error: err})
	}
}

// Close gives the stream up unless it has ended on both sides, as the last step of whoever used it.
func (s *Stream) Close() error {
	s.Cancel(nil)
	return nil
}

// violated ends a stream whose other side does not keep to the rules.
func (s *Stream) violated(what string) {
	err := &rpc.Error{Code: "invalid_params", Message: fmt.Sprintf("%s on stream %d", what, s.ID)}
	s.finish(err, false)
	s.mux.answer(message{Type: "stream.cancel", Stream: s.ID, Error: err})
}

// finish ends the stream with the lane's lock held. What came before a proper end can still be read.
func (s *Stream) finish(err *rpc.Error, proper bool) {
	if s.closed {
		return
	}
	s.closed, s.err = true, err
	if !proper {
		s.pending, s.read = nil, 0
		if err == nil {
			s.err = &rpc.Error{Code: "unavailable", Message: fmt.Sprintf("Stream %d closed", s.ID)}
		}
	}
	if s.mux.streams[s.ID] == s {
		delete(s.mux.streams, s.ID)
		s.mux.count()
	}
	s.readable.Broadcast()
	s.writable.Broadcast()
	close(s.done)
}
