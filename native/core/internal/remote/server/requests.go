package server

import (
	"math"
	"slices"
	"strings"
	"time"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/devices"
	"github.com/kettuai/kettu/native/core/internal/remote/outbox"
	"github.com/kettuai/kettu/native/core/internal/remote/port"
	"github.com/kettuai/kettu/native/core/internal/remote/protocol"
	"github.com/kettuai/kettu/native/core/internal/remote/rpc"
	"github.com/kettuai/kettu/native/core/internal/remote/uploads"
)

const (
	// mostPending is how many requests are kept whose answer is not there yet, and mostNoted how many of
	// those that the device's activity names.
	mostPending = 4096
	mostNoted   = 64
	// deepest is how far within a request a stream may be named.
	deepest = 64
	// mostLogged is how much of an error's text the log has.
	mostLogged = 240
)

// message is one between the device and a host behind its session, with what any of them may have.
type message struct {
	text js.Value
	kind string
	// id is that of a request or its answer, if it has one.
	id     int64
	hasID  bool
	method string
	params js.Value
	// result is the answer's, and event that of an event.
	result, event js.Value
}

func read(text js.Value) message {
	fields := text.Fields("type", "id", "method", "params", "result", "event")
	m := message{text: text, params: fields[3], result: fields[4], event: fields[5]}
	m.kind, _ = fields[0].String()
	m.id, m.hasID = fields[1].SafeInteger()
	m.method, _ = fields[2].String()
	return m
}

func (m message) isAnswer() bool { return m.kind == "response" || m.kind == "error" }

// kept is the message in memory of its own, for one that has to wait.
func (m message) kept() message { return read(slices.Clone(m.text)) }

// handle does what the device asks for on its session's connection. turn is held.
func (s *session) handle(m message) {
	field := func(name string) js.Value { return m.text.Fields(name)[0] }
	switch m.kind {
	case "request":
		if m.hasID {
			s.request(m)
		}
	case "ack":
		if received, ok := field("received").SafeInteger(); ok {
			s.outbox.Ack(received)
		}
	case "pace":
		s.setPace(field("ms"))
	case "relay.prefer":
		if regions := s.server.Regions; regions != nil && regions.Offered() {
			regions.Prefers(s.device, m.text)
		}
	case "rename":
		if _, ok := s.server.RenameDevice(s.device, field("name"), "device"); !ok {
			s.server.Log("warn", "Device "+s.device+" asked for a name that is none")
		}
	case "stream.open":
		// An id it may not open, or opened before, would make each later word on it mean either.
		if !s.uploads.Open(field("stream"), field("size")) {
			s.close(protocol.Invalid)
		}
	case "forward.open":
		stream, ok := s.uploads.Take(field("stream"))
		if !ok {
			s.close(protocol.Invalid)
			return
		}
		s.pages.Open(stream, m.text)
	case "stream.end", "stream.cancel":
		id, ok := field("stream").SafeInteger()
		stream := uint32(id)
		switch {
		case !ok || id < 0 || id > math.MaxUint32:
		case m.kind == "stream.end":
			if !s.pages.CloseWrite(stream) {
				s.uploads.End(stream)
			}
		case stream%2 == 0:
			s.downloads.cancel(stream)
		case !s.pages.Cancel(stream):
			s.uploads.Cancel(stream)
		}
	}
}

// setPace is the device asking for updates no more than once in so many milliseconds, as it does while
// nobody looks at it.
func (s *session) setPace(ms js.Value) {
	pace, ok := ms.Number()
	ok = ok && !math.IsInf(pace, 0)
	s.mu.Lock()
	was := s.inFront()
	if ok {
		s.pace = pace
	}
	pace = s.pace
	is := s.inFront()
	s.mu.Unlock()
	s.agent.Send(js.Value(`{"type":"pace","ms":` + js.FormatNumber(pace) + `}`))
	if ok && s.version >= protocol.Resume {
		s.outbox.Pace(time.Duration(js.Whole(js.Round(pace))) * time.Millisecond)
	}
	if was != is {
		s.sync(is)
	}
	if was && !is {
		s.server.notInFront()
	}
}

// request passes a request on to whoever answers it, unless a device may not make it.
func (s *session) request(m message) {
	if m.id < 0 {
		// Those are the session's own on the port, whose answers stay here.
		s.server.Log("warn", "Device "+s.device+" sent a request with a negative id")
		return
	}
	s.arrived(m)
	server := s.server
	switch {
	case forbidden(m):
		server.Log("warn", "Device "+s.device+" asked for "+m.method+", which devices may not call")
		s.refuse(m)
	case server.admin[m.method]:
		s.askAdmin(m)
	case strings.HasPrefix(m.method, "terminals."):
		s.terminals.ask(m)
	case server.phones[m.method]:
		s.phones.ask(m)
	case server.desktop[m.method]:
		s.desktop.ask(m)
	case m.method == "notifications.get" || m.method == "notifications.set":
		s.askNotifications(m)
	case m.method == "file.read":
		go s.readFile(m.kept())
	case m.method == "file.archive":
		go s.archiveFiles(m.kept())
	case m.method == "media.read":
		go s.readMedia(m.kept())
	case m.method == "artifacts.openFrame":
		s.openFrame(m)
	case m.method == "artifacts.closeFrame":
		s.closeFrame(m)
	case m.method == "artifacts.frameRuntime":
		s.frameRuntime(m)
	default:
		s.forward(m)
	}
}

// arrived notes a request for its answer's place in the line and for the log.
func (s *session) arrived(m message) {
	trace := outbox.Trace{Name: m.method, Started: time.Now()}
	named := m.params.Fields("sessionId", "id")
	trace.Session, _ = named[0].String()
	if strings.HasPrefix(m.method, "terminals.") {
		trace.Terminal, _ = named[1].String()
	}
	if trace.Name == "" {
		trace.Name = "unknown"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.last = max(s.last, m.id)
	if len(s.pending) >= mostPending {
		// A device that asks and never reads does not fill the memory; its oldest requests go unnoted.
		oldest := m.id
		for id := range s.pending {
			oldest = min(oldest, id)
		}
		delete(s.pending, oldest)
	}
	s.pending[m.id] = trace
}

// trace is what arrived noted of a request, whose answer there is now.
func (s *session) trace(id int64) outbox.Trace {
	s.mu.Lock()
	defer s.mu.Unlock()
	trace := s.pending[id]
	delete(s.pending, id)
	return trace
}

// forbidden tells the requests that only this computer's own windows, or this program itself, may make
// of the agent host, which checks them too.
func forbidden(m message) bool {
	switch m.method {
	case "media.open", "media.authorize", "artifacts.content", "artifacts.served", "artifacts.runtime":
		return true
	case "attachments.add", "files.upload":
		// The grant is for a file that a window of this computer was given.
		return m.params.Fields("source")[0].Object().Has("grantId")
	}
	return false
}

func (s *session) refuse(m message) {
	s.fail(m.id, s.server.Texts.Error("forbidden", "remote.deviceMayNotCall", "method", m.method))
}

// fail answers a request with why it failed.
func (s *session) fail(id int64, why *rpc.Error) { s.outbox.Fail(id, why, s.trace(id)) }

// askAdmin has the app itself answer a request.
func (s *session) askAdmin(m message) {
	id, method := m.id, m.method
	if s.server.Admin == nil {
		s.server.Log("warn", "Device "+s.device+" asked for "+method+", which it may not call")
		s.refuse(m)
		return
	}
	s.server.Admin(s.device, method, m.params, func(result js.Value, failed *rpc.Error) {
		if failed != nil {
			s.server.Log("warn", "Device "+s.device+"'s "+method+" failed ("+failed.Code+"): "+oneLine(english(failed)))
			s.fail(id, failed)
			return
		}
		s.answer(id, result)
	})
}

func oneLine(text string) string {
	line := []rune(strings.Join(strings.Fields(text), " "))
	return string(line[:min(len(line), mostLogged)])
}

// askNotifications reads or changes what the device wants to be notified of by this host. The agent
// host never hears of it.
func (s *session) askNotifications(m message) {
	notifications := s.server.Notifications
	switch {
	case notifications == nil || s.version < protocol.Push:
		s.fail(m.id, s.server.Texts.Error("unavailable", "remote.noNotifications"))
	case m.method == "notifications.get":
		s.answer(m.id, notifications.Get(s.device))
	default:
		result, failed := notifications.Set(s.device, m.params)
		if failed != nil {
			s.fail(m.id, failed)
			return
		}
		s.answer(m.id, result)
	}
}

// forward passes a request on to the agent host, as it was written but for what the device uploaded for
// it and what it shows while nobody looks at it.
func (s *session) forward(m message) {
	switch m.method {
	case "sessions.show":
		m.text = s.show(m)
	case "bots.show":
		m.text = s.showBot(m)
	}
	s.mu.Lock()
	s.titles.asked(m)
	if kind := noted[m.method]; kind != "" && len(s.noted) < mostNoted {
		session, _ := m.params.Fields("sessionId")[0].String()
		s.noted[m.id] = note{kind, session, s.titles.of(session)}
	}
	s.mu.Unlock()
	if named := streamsIn(m); len(named) > 0 {
		s.withUploads(m, named)
		return
	}
	s.agent.Send(m.text)
}

// note is a request that the device's activity names once it succeeded, with the title the session had
// as the device asked.
type note struct {
	kind, session string
	title         *string
}

var noted = map[string]string{
	"sessions.create":  devices.SessionCreated,
	"sessions.archive": devices.SessionArchived,
	"sessions.delete":  devices.SessionDeleted,
}

// place is where a request names an upload.
type place struct {
	at     js.Path
	stream js.Value
}

const streamKey = "$stream"

func streamsIn(m message) (named []place) {
	if !strings.Contains(string(m.text), streamKey) {
		return nil
	}
	m.params.Walk(deepest, func(at js.Path, value js.Value) bool {
		if !value.IsObject() {
			return value.IsArray()
		}
		if members := value.Members(); len(members) == 1 && members[0].Name == streamKey {
			named = append(named, place{append(js.Path{"params"}, at...), members[0].Value})
			return false
		}
		return true
	})
	return named
}

// withUploads passes on a request with the bytes of the uploads it names. Those not whole yet are waited
// for while the requests after it go on.
func (s *session) withUploads(m message, named []place) {
	claimed := make([]*uploads.Upload, 0, len(named))
	release := func() {
		for _, upload := range claimed {
			upload.Release()
		}
	}
	here := true
	for _, place := range named {
		// All are claimed at once, so that one named twice fails here.
		upload, failed := s.uploads.Claim(place.stream)
		if failed != nil {
			release()
			s.fail(m.id, failed)
			return
		}
		claimed = append(claimed, upload)
		here = here && upload.Here()
	}
	send := func() {
		defer release()
		text, files := m.text, make([]port.File, len(claimed))
		for i, upload := range claimed {
			data, size, failed := upload.Read(s.ctx)
			if failed != nil {
				s.fail(m.id, failed)
				return
			}
			files[i] = port.File{At: named[i].at, Size: size, Data: data}
			text, _ = text.Put(named[i].at, js.Value("null"))
		}
		s.agent.SendFiles(text, files)
	}
	if here {
		send()
		return
	}
	m = m.kept()
	go send()
}
