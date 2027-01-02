package server

import (
	"context"
	"maps"
	"slices"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/port"
	"github.com/kettuai/kettu/native/core/internal/remote/rpc"
)

// listID is the id of the side's own question for all terminals, which no request of a device has.
const listID = -1

// terminals are the device's terminals. What is typed and shown passes through; that it opened or closed
// one is noted in its activity, with the project.
type terminals struct {
	*side
	// projects are those of all terminals, and open those of the ones the device has open.
	projects, open map[string]string
}

func newTerminals(s *session) *terminals {
	t := &terminals{projects: map[string]string{}, open: map[string]string{}}
	texts := s.server.Texts
	t.side = newSide(s, sideHost{
		open:        s.server.Ports.Terminals,
		unavailable: func() *rpc.Error { return texts.Error("host_restarted", "terminal.notRunning") },
		tooMany:     func() *rpc.Error { return texts.Error("busy", "terminal.tooMany") },
		first:       js.Value(js.Stringify(request{"request", listID, "terminals.list", struct{}{}})),
		told: func(result js.Value) {
			for _, terminal := range result.Array() {
				t.learn(terminal)
			}
		},
		goes: func(m message, asked *call) {
			if m.method == "terminals.kill" {
				// Looked up now, as the host says that it is gone before it answers.
				if asked.project = t.open[asked.terminal]; asked.project == "" {
					asked.project = t.projects[asked.terminal]
				}
			}
		},
		comes: t.comes,
		lost: func(refuse func()) {
			s.server.Log("warn", "The terminal port of device "+s.device+" closed")
			ids := slices.AppendSeq([]string{}, maps.Keys(t.open))
			slices.Sort(ids)
			// Before the errors, so that the device knows its terminals ended first.
			s.send(js.Value(js.Stringify(struct {
				Type string   `json:"type"`
				IDs  []string `json:"ids"`
			}{"terminals.restarted", ids})))
			refuse()
		},
		ends: func(final bool) {
			for id, project := range t.open {
				if final {
					s.server.Activity.LeftTerminal(s.device, id, project)
				} else {
					s.server.Activity.ClosedTerminal(s.device, id, project)
				}
			}
			clear(t.open)
			clear(t.projects)
		},
	})
	return t
}

func (t *terminals) ask(m message) {
	if s := t.session; !s.server.Facts().Terminal {
		s.fail(m.id, notAllowed(s.server))
		return
	}
	t.side.ask(m)
}

func notAllowed(s *Server) *rpc.Error {
	return s.Texts.Error("terminal_not_allowed", "terminal.notAllowed")
}

func (t *terminals) comes(m message, asked *call) bool {
	if m.kind == "event" {
		fields := m.event.Fields("type", "info", "id")
		switch kind, _ := fields[0].String(); kind {
		case "terminal.info":
			t.learn(fields[1])
		case "terminal.removed":
			id, _ := fields[2].String()
			delete(t.projects, id)
			delete(t.open, id)
		}
	}
	if asked == nil || m.kind != "response" {
		return true
	}
	switch asked.method {
	case "terminals.create", "terminals.signIn":
		t.opened(t.learn(m.result))
	case "terminals.attach":
		t.opened(asked.terminal)
	case "terminals.kill":
		delete(t.open, asked.terminal)
		if asked.project != "" {
			t.session.server.Activity.ClosedTerminal(t.session.device, asked.terminal, asked.project)
		}
	}
	return true
}

// learn keeps the project of a terminal and returns its id.
func (t *terminals) learn(terminal js.Value) string {
	fields := terminal.Fields("id", "projectPath")
	id, isID := fields[0].String()
	project, isProject := fields[1].String()
	if !isID || !isProject {
		return ""
	}
	t.projects[id] = project
	return id
}

func (t *terminals) opened(id string) {
	project := t.projects[id]
	if project == "" || t.open[id] != "" {
		return
	}
	t.open[id] = project
	t.session.server.Activity.OpenedTerminal(t.session.device, id, project)
}

// phones is the host of phones and simulators. A device that says so hears of their list only while
// someone looks at it, as the host looks for phones as long as anyone does.
type phones struct {
	*side
	pauses bool
	// front tells whether someone looks at the device; asks that it asked for the list, and watches that
	// the host was told so. latest is the request that said it last.
	front, asks, watches bool
	latest               int64
	asked                int64
}

func newPhones(s *session, pauses bool) *phones {
	p := &phones{pauses: pauses, front: true}
	texts := s.server.Texts
	p.side = newSide(s, sideHost{
		open: func(ctx context.Context, device PortDevice) (*port.Port, error) {
			device.DeviceListWatch = pauses
			return s.server.Ports.Phones(ctx, device)
		},
		unavailable: func() *rpc.Error { return texts.Error("unavailable", "devices.hostNotRunning") },
		tooMany:     func() *rpc.Error { return texts.Error("busy", "devices.tooMany") },
		comes: func(m message, asked *call) bool {
			if m.kind == "error" && m.hasID && m.id == p.latest {
				p.watches = false
				p.asks = p.asks && m.id < 0
			}
			if m.isAnswer() && m.id < 0 {
				return false
			}
			return s.path().Via != MainRelay || !isFrame(m, "device.frame")
		},
		lost: func(refuse func()) {
			s.server.Log("warn", "The device port of paired device "+s.device+" closed")
			refuse()
			s.send(js.Value(`{"type":"event","event":{"type":"devices.restarted"}}`))
		},
		ends: func(bool) { p.asks, p.watches, p.latest = false, false, 0 },
	})
	return p
}

func isFrame(m message, kind string) bool {
	said, _ := m.event.Fields("type")[0].String()
	return m.kind == "event" && said == kind
}

func (p *phones) ask(m message) {
	s := p.session
	if m.method == "devices.watch" && s.path().Via == MainRelay {
		s.fail(m.id, s.server.Texts.Error("restricted", "devices.mainRelayRestricted"))
		return
	}
	watches := m.method == "devices.watchList"
	if !watches && m.method != "devices.unwatchList" || m.params.Exists() && (!m.params.IsObject() || len(m.params.Object()) > 0) {
		p.side.ask(m)
		return
	}
	p.mu.Lock()
	var to *port.Port
	p.asks, p.watches, p.latest = watches, watches && (p.front || !p.pauses), m.id
	if !p.watches && p.state == idle {
		// There is nothing to end, or nothing to begin yet.
		s.answer(m.id, nil)
	} else {
		if watches && !p.watches {
			// The host's answer is the same, and it says whether it runs.
			m = read(m.text.With("method", js.Value(`"devices.unwatchList"`)))
		}
		to = p.take(&m)
	}
	p.mu.Unlock()
	if to != nil {
		to.Send(m.text)
	}
}

// show tells the host whether the device still wants the list now that someone looks at it, or nobody.
func (p *phones) show(front bool) {
	p.mu.Lock()
	wants := front && p.asks
	p.front = front
	if !p.pauses || p.state == ended || wants == p.watches {
		p.mu.Unlock()
		return
	}
	method := "devices.unwatchList"
	if wants {
		method = "devices.watchList"
	}
	p.asked--
	p.watches, p.latest = wants, p.asked
	m := read(js.Value(js.Stringify(request{"request", p.asked, method, struct{}{}})))
	to := p.take(&m)
	p.mu.Unlock()
	if to != nil {
		to.Send(m.text)
	}
}

// desktop is this computer's screen.
type desktop struct{ *side }

func newDesktop(s *session) desktop {
	return desktop{newSide(s, sideHost{
		open: func(ctx context.Context, device PortDevice) (*port.Port, error) {
			return s.server.Ports.Desktop(ctx, device, s.path().short())
		},
		unavailable: func() *rpc.Error {
			return &rpc.Error{Code: "unavailable", Message: "Remote desktop is unavailable on this host"}
		},
		tooMany: func() *rpc.Error {
			return &rpc.Error{Code: "busy", Message: "Too many remote desktop requests in flight"}
		},
		comes: func(m message, _ *call) bool {
			return s.path().carriesScreen() || !isFrame(m, "remoteDesktop.frame")
		},
		lost: func(refuse func()) {
			s.server.Log("info", "The remote desktop port of paired device "+s.device+" closed")
			refuse()
		},
	})}
}

func (d desktop) ask(m message) {
	s := d.session
	switch {
	case s.server.desktopHere[m.method]:
		s.fail(m.id, &rpc.Error{Code: "forbidden",
			Message: `Method "` + m.method + `" is only allowed locally on the host computer`})
	case m.method == "remoteDesktop.open" && !s.path().carriesScreen():
		s.fail(m.id, noScreen(s.server))
	default:
		d.side.ask(m)
	}
}

func noScreen(s *Server) *rpc.Error {
	return s.Texts.Error("restricted", "remoteDesktop.officialRelayRestricted")
}

// moved ends what may not go the way the session's connection is now.
func (s *session) moved(to Path) {
	if !to.carriesScreen() {
		s.desktop.stop(noScreen(s.server))
	}
	if to.Via == MainRelay {
		s.phones.stop(s.server.Texts.Error("restricted", "devices.mainRelayRestricted"))
	}
}

// stop closes the port unless there is none.
func (d *side) stop(why *rpc.Error) {
	d.mu.Lock()
	runs := d.state == opening || d.state == running
	d.mu.Unlock()
	if runs {
		d.close(why)
	}
}
