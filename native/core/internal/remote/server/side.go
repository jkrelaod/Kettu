package server

import (
	"context"
	"encoding/base64"
	"maps"
	"slices"
	"sync"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/port"
	"github.com/kettuai/kettu/native/core/internal/remote/rpc"
)

// mostWaiting is how many requests a device may have at one of the other hosts.
const mostWaiting = 1024

// side is the device's way to another host of this computer than the agent host, for the requests that
// are for it. The port opens at the first of them, and again at the next one after it was lost.
type side struct {
	session *session
	sideHost

	mu    sync.Mutex
	state sideState
	port  *port.Port
	// opens counts the ports, so that one which opens after its time is closed.
	opens int
	// queued are the requests that wait for the port, and waiting those the host has not answered.
	queued  []message
	waiting map[int64]*call
}

// sideHost is what differs between the hosts. Its functions are called with the side's mu held, but for
// open. All but the first three may be nil.
type sideHost struct {
	open                 func(ctx context.Context, device PortDevice) (*port.Port, error)
	unavailable, tooMany func() *rpc.Error
	// first is a request of the side's own that has to be answered before any of the device goes, and
	// told takes the answer.
	first js.Value
	told  func(result js.Value)
	// goes hears of each request that goes to the host, and comes of what the host says; that goes on to
	// the device unless it returns nothing.
	goes  func(m message, asked *call)
	comes func(m message, asked *call) bool
	// lost hears that the host closed the port, and refuse then answers what waited. ends hears of every
	// port's end, with final when the session is over.
	lost func(refuse func())
	ends func(final bool)
}

// call is a request that waits for its answer, with the project of the terminal it names, for that kind.
type call struct{ method, terminal, project string }

type sideState int

const (
	idle sideState = iota
	opening
	running
	ended
)

func newSide(s *session, host sideHost) *side {
	return &side{session: s, sideHost: host, waiting: map[int64]*call{}}
}

// ask passes a request of the device on to the host. Those of one session come one after the other.
func (d *side) ask(m message) {
	d.mu.Lock()
	to := d.take(&m)
	d.mu.Unlock()
	if to != nil {
		to.Send(m.text)
	}
}

// take returns the port a request goes to now, if it does not have to wait for one; mu is held.
func (d *side) take(m *message) *port.Port {
	if d.state == ended {
		return nil
	}
	if m.id >= 0 && len(d.queued)+len(d.waiting) >= mostWaiting {
		d.session.fail(m.id, d.tooMany())
		return nil
	}
	if d.state == running {
		d.went(*m)
		return d.port
	}
	d.queued = append(d.queued, m.kept())
	if d.state == idle {
		d.state = opening
		d.opens++
		go d.run(d.opens)
	}
	return nil
}

func (d *side) went(m message) {
	if m.id < 0 {
		return
	}
	asked := &call{method: m.method}
	asked.terminal, _ = m.params.Fields("id")[0].String()
	if d.goes != nil {
		d.goes(m, asked)
	}
	d.waiting[m.id] = asked
}

// run opens a port, sends what waited for it, and passes on what the host says until it is closed.
func (d *side) run(turn int) {
	to, _ := d.open(d.session.ctx, PortDevice{ID: d.session.device, Name: d.session.called()})
	d.mu.Lock()
	if turn != d.opens {
		d.mu.Unlock()
		if to != nil {
			to.Close()
		}
		return
	}
	if to == nil {
		d.end(false, d.refuser(d.unavailable()))
		d.mu.Unlock()
		return
	}
	d.port = to
	d.mu.Unlock()
	if d.first == nil {
		d.flush(to)
	} else {
		to.Send(d.first)
	}
	for first := d.first != nil; ; {
		got, err := to.Read()
		if err != nil {
			break
		}
		m := read(got.Filled(asBase64))
		if first && m.isAnswer() && m.hasID && m.id == listID {
			first = false
			d.mu.Lock()
			d.told(m.result)
			d.mu.Unlock()
			d.flush(to)
			continue
		}
		if !d.said(to, m) {
			return
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.port != to {
		return
	}
	to.Close()
	refuse := d.refuser(d.unavailable())
	if d.lost != nil {
		d.end(false, func() { d.lost(refuse) })
		return
	}
	d.end(false, refuse)
}

// asBase64 is how binary values travel in JSON.
func asBase64(part port.Part) js.Value {
	text := make([]byte, 0, base64.StdEncoding.EncodedLen(len(part.Data))+2)
	return append(base64.StdEncoding.AppendEncode(append(text, '"'), part.Data), '"')
}

// flush sends what waited for the port, and what comes meanwhile, in order.
func (d *side) flush(to *port.Port) {
	for {
		d.mu.Lock()
		if d.port != to {
			d.mu.Unlock()
			return
		}
		queued := d.queued
		d.queued = nil
		for _, m := range queued {
			d.went(m)
		}
		if len(queued) == 0 {
			d.state = running
		}
		d.mu.Unlock()
		if len(queued) == 0 {
			return
		}
		for _, m := range queued {
			to.Send(m.text)
		}
	}
}

// said passes on what the host said; false once its port is not the side's any more.
func (d *side) said(from *port.Port, m message) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.port != from {
		return false
	}
	var asked *call
	if m.isAnswer() && m.hasID {
		asked = d.waiting[m.id]
		delete(d.waiting, m.id)
	}
	if d.comes == nil || d.comes(m, asked) {
		d.session.pass(m)
	}
	return true
}

// close ends the port. With why, whoever waits hears it and a later request opens another port; without,
// the session is over.
func (d *side) close(why *rpc.Error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.state == ended {
		return
	}
	d.opens++
	if d.port != nil {
		d.port.Close()
	}
	if why == nil {
		d.end(true, func() {})
		d.state = ended
		return
	}
	d.end(false, d.refuser(why))
}

// end forgets the port and its requests; mu is held.
func (d *side) end(final bool, refuse func()) {
	d.port, d.state = nil, idle
	refuse()
	if d.ends != nil {
		d.ends(final)
	}
	d.queued = nil
	clear(d.waiting)
}

// refuser answers all requests that wait.
func (d *side) refuser(why *rpc.Error) func() {
	return func() {
		for _, m := range d.queued {
			if m.id >= 0 {
				d.session.fail(m.id, why)
			}
		}
		for _, id := range slices.Sorted(maps.Keys(d.waiting)) {
			d.session.fail(id, why)
		}
	}
}
