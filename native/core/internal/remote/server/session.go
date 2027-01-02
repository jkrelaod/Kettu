package server

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/channel"
	"github.com/kettuai/kettu/native/core/internal/remote/devices"
	"github.com/kettuai/kettu/native/core/internal/remote/forward"
	"github.com/kettuai/kettu/native/core/internal/remote/outbox"
	"github.com/kettuai/kettu/native/core/internal/remote/port"
	"github.com/kettuai/kettu/native/core/internal/remote/protocol"
	"github.com/kettuai/kettu/native/core/internal/remote/rpc"
	"github.com/kettuai/kettu/native/core/internal/remote/uploads"
)

const (
	// behind is the pace, in milliseconds, from which on nobody looks at the device that asks for it.
	behind = 1000
	// handOver is how long the last message on a connection may take once another one is there.
	handOver = 2 * time.Second
)

type stage int

const (
	// A session is open on a connection, or away while it waits for its device. It is closing while the
	// device is told why.
	open stage = iota
	away
	closing
	closed
)

// session is what a device has open here. It is on one connection at a time; from version 2 on it goes
// on with the next one, and from version 3 on the device may keep a second one ready.
type session struct {
	server  *Server
	device  string
	version int
	since   time.Time
	// ctx ends with the session, which cancel brings about.
	ctx    context.Context
	cancel context.CancelFunc

	outbox    *outbox.Outbox
	uploads   *uploads.Uploads
	downloads downloads
	// pages are the device's connections to servers of this computer that an agent opened for it.
	pages *forward.Pages
	// files and media are the places for what is read of this computer's files.
	files, media slots
	agent        *port.Port
	terminals    *terminals
	phones       *phones
	desktop      desktop

	// turn is held while a message of the device is handled, and while the session gets or loses a
	// connection, so that these come one after the other.
	turn sync.Mutex
	// shown is used in turn alone.
	shown shown

	// streams tells that the device takes long answers as bytes.
	streams atomic.Bool

	mu      sync.Mutex
	name    string
	stage   stage
	current *connection
	standby *connection
	// stop has what waits be written to `current` no longer, and written is closed once it is not.
	stop    context.CancelFunc
	written chan struct{}
	token   string
	// moves counts the connections, so that a session that waited too long is not one that went on.
	moves int
	// pace is how many milliseconds the device wants between updates.
	pace float64
	// last is the latest request that arrived here, which a device that comes back has to know.
	last    int64
	pending map[int64]outbox.Trace
	titles  titles
	noted   map[int64]note
	// asked has those who wait for what the session itself asks the agent host for, by the ids, which
	// count down from -1.
	asked     map[int64]chan message
	lastAsked int64
	// readsList tells that the device reads the list of relays. list and own are what it heard last.
	readsList bool
	list, own telling
	// in and out are the bytes of the connections before.
	in, out int64
}

func newSession(c *connection, device devices.Device, version int, agent *port.Port) *session {
	s := c.server
	session := &session{server: s, device: device.ID, name: device.Name, version: version, since: time.Now(),
		agent: agent, pending: map[int64]outbox.Trace{}, noted: map[int64]note{},
		asked: map[int64]chan message{}, files: make(slots, mostStreams), media: make(slots, mostStreams)}
	session.ctx, session.cancel = context.WithCancel(context.Background())
	session.outbox = outbox.New(outbox.Options{
		Acks: version >= protocol.Resume,
		Behind: func() {
			s.Log("warn", "Device "+device.ID+" fell too far behind, so its session ended")
			go session.end()
		},
		Dropped: func(count int) {
			s.Log("info", "Dropped "+js.Stringify(count)+" messages for device "+device.ID+", which is behind")
		},
		Written: session.logDelivery,
	})
	session.uploads = s.Uploads.Of(device.ID, func(stream uint32, why *rpc.Error) {
		s.Log("warn", "Device "+device.ID+"'s upload failed: "+english(why))
		session.outbox.EndStream(stream, why)
	})
	session.downloads.most = mostOnTheWay(version)
	session.pages = &forward.Pages{
		Texts: s.Texts,
		Send: func(ctx context.Context, stream uint32, data []byte) error {
			return session.outbox.SendBytes(ctx, stream, data, session.downloads.most)
		},
		End: func(stream uint32, why *rpc.Error) { session.outbox.EndStream(stream, why) },
		Log: s.Log,
	}
	session.terminals = newTerminals(session)
	session.phones = newPhones(session, c.hello.Has(protocol.DeviceListFeature))
	session.desktop = newDesktop(session)
	return session
}

// english is what the log says of an error.
func english(e *rpc.Error) string {
	if e.Log != "" {
		return e.Log
	}
	return e.Message
}

// isLive tells whether the session goes on; mu is held.
func (s *session) isLive() bool { return s.stage == open || s.stage == away }

// inFront tells whether someone looks at the device; mu is held.
func (s *session) inFront() bool { return s.stage == open && s.pace < behind }

func (s *session) called() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.name
}

func (s *session) connection() *connection {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.current
}

// path is the way the device is connected now.
func (s *session) path() Path {
	if c := s.connection(); c != nil {
		return c.origin.Path
	}
	return Path{Via: Direct}
}

// send sends a message of the host's own.
func (s *session) send(message js.Value) { s.outbox.Send(message) }

// start begins on the connection whose hello opened the session.
func (s *session) start(c *connection) {
	// What the device showed before it was started anew says nothing any more.
	s.server.focus(s.device, s.server.shownBy(s.device))
	s.mu.Lock()
	over := s.stage != open // As when the device was removed meanwhile.
	if !over {
		s.carry(c, nil, false, 0, nil)
	}
	s.mu.Unlock()
	if over {
		c.end()
		return
	}
	s.welcomed()
	go s.hear()
}

// welcomed tells a device of the relays after each welcome.
func (s *session) welcomed() {
	s.mu.Lock()
	reads := s.readsList
	s.mu.Unlock()
	if reads {
		s.server.Regions.Seen(s.device)
	}
	s.tellRegions()
}

// carry has a connection take what waits for the device, of which it has the first `received` messages.
// previous is the one before, which may be the same, and keeps tells that it stays as the standby. mu
// is held.
func (s *session) carry(c, previous *connection, keeps bool, received int64, resumed *protocol.Resumed) {
	before := s.written
	if s.stop != nil {
		s.stop()
	}
	ctx, stop := context.WithCancel(c.ctx)
	written := make(chan struct{})
	s.current, s.stop, s.written = c, stop, written
	s.moves++
	if s.version >= protocol.Keepalive {
		c.keep()
	}
	welcome := s.welcome(c, resumed)
	s.list.again()
	s.own.again()
	go func() {
		defer close(written)
		if previous == c {
			<-before // What it still wrote would come behind the welcome.
		}
		if c.say(welcome) != nil {
			c.end()
		}
		if before != nil {
			if previous != nil && previous != c {
				late := time.AfterFunc(handOver, previous.end)
				<-before
				late.Stop()
			}
			<-before
		}
		if keeps {
			previous.say(standingBy)
		}
		if s.outbox.Run(ctx, c.channel, received) != nil && ctx.Err() == nil {
			c.end()
		}
	}()
}

// standingBy tells a connection that it is the standby of its session now.
var standingBy = struct {
	Type string `json:"type"`
}{"standby"}

// resume goes on with a connection whose device has the first `received` messages; false when it cannot
// have them, or the session is over. With keep, the connection before stays as the standby.
func (s *session) resume(c *connection, received int64, keep bool) bool {
	s.turn.Lock()
	defer s.turn.Unlock()
	return s.moveTo(c, received, keep)
}

func (s *session) moveTo(c *connection, received int64, keep bool) bool {
	s.mu.Lock()
	if !s.isLive() || s.version < protocol.Resume || !s.outbox.Resumes(received) {
		s.mu.Unlock()
		return false
	}
	wasInFront, previous := s.inFront(), s.current
	var over []*connection
	if s.standby == c {
		s.standby = nil
	}
	keeps := false
	if previous != nil && previous != c {
		s.count(previous)
		left := previous
		if keeps = keep && s.version >= protocol.Keepalive; keeps {
			left, s.standby = s.standby, previous
		}
		over = append(over, left)
	}
	s.stage = open
	s.carry(c, previous, keeps, received, &protocol.Resumed{Request: s.last})
	isInFront := s.inFront()
	s.mu.Unlock()
	for _, left := range over {
		if left != nil {
			left.end()
		}
	}
	s.moved(c.origin.Path)
	if !wasInFront && isInFront {
		s.sync(true)
	}
	if previous != nil {
		// What was half sent on the connection before is sent again on this one.
		s.dropStreams()
	}
	s.welcomed()
	return true
}

// join keeps a connection ready beside the session's own.
func (s *session) join(c *connection) bool {
	s.turn.Lock()
	s.mu.Lock()
	joins := s.isLive() && s.version >= protocol.Keepalive && c != s.current
	previous := s.standby
	if joins {
		s.standby = c
	}
	s.mu.Unlock()
	s.turn.Unlock()
	if !joins {
		return false
	}
	c.keep()
	if previous != nil {
		previous.end()
	}
	c.say(standingBy)
	return true
}

// left is called when one of the session's connections is over. The session waits for its device then,
// or ends with it.
func (s *session) left(c *connection) {
	s.turn.Lock()
	defer s.turn.Unlock()
	s.mu.Lock()
	if c == s.standby {
		s.standby = nil
	}
	if c != s.current {
		s.mu.Unlock()
		return
	}
	wasInFront := s.inFront()
	s.count(c)
	s.stop()
	s.current = nil
	if s.stage != open {
		s.mu.Unlock()
		return
	}
	if s.version < protocol.Resume {
		s.mu.Unlock()
		s.end()
		return
	}
	s.stage = away
	patience := s.server.Times.Away
	if s.pace >= behind {
		patience = s.server.Times.AwayBehind
	}
	moves := s.moves
	time.AfterFunc(patience, func() {
		s.mu.Lock()
		gone := s.stage == away && s.moves == moves
		s.mu.Unlock()
		if gone {
			s.end()
		}
	})
	s.mu.Unlock()
	if wasInFront {
		s.sync(false)
		s.server.notInFront()
	}
	s.dropStreams()
	s.server.Changed()
}

// dropStreams gives up what the device was sending when its connection ended.
func (s *session) dropStreams() {
	s.uploads.DropUnfinished()
	s.pages.Drop()
}

// close tells the device why, where it is connected, and ends the session. It returns once that is done.
func (s *session) close(reason string) {
	s.mu.Lock()
	if !s.isLive() {
		s.mu.Unlock()
		<-s.ctx.Done()
		return
	}
	wasInFront := s.inFront()
	s.stage = closing
	current, standby := s.current, s.standby
	s.mu.Unlock()
	s.server.Changed()
	if wasInFront {
		s.server.notInFront()
	}
	s.closePorts()
	var told sync.WaitGroup
	for _, c := range []*connection{current, standby} {
		if c != nil {
			told.Go(func() { c.close(reason) })
		}
	}
	told.Wait()
	s.end()
}

func (s *session) closePorts() {
	s.agent.Close()
	s.terminals.close(nil)
	s.phones.close(nil)
	s.desktop.close(nil)
}

// end ends the session at once. The device's next hello finds nothing to go on with.
func (s *session) end() {
	s.mu.Lock()
	if s.stage == closed {
		s.mu.Unlock()
		return
	}
	wasInFront := s.inFront()
	s.stage = closed
	current, standby, token := s.current, s.standby, s.token
	s.standby = nil
	s.mu.Unlock()
	s.outbox.Close()
	s.uploads.Close()
	s.pages.Close()
	s.closePorts()
	for _, c := range []*connection{current, standby} {
		if c != nil {
			c.end()
		}
	}
	s.server.ended(s, token)
	if wasInFront {
		s.server.notInFront()
	}
	s.cancel()
}

// count adds what a connection carried to the session's; mu is held.
func (s *session) count(c *connection) {
	s.in += c.in.Swap(0)
	s.out += c.out.Swap(0)
}

func (s *session) report() (report Report, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.current
	if c == nil || s.stage != open {
		return Report{}, false
	}
	report = Report{Device: s.device, Path: c.origin.Path, Address: c.origin.Address, Since: s.since.UnixMilli(),
		BytesIn: s.in + c.in.Load(), BytesOut: s.out + c.out.Load()}
	if rtt := c.rtt.Load(); rtt >= 0 {
		report.RTT = &rtt
	}
	if s.standby != nil {
		report.Standby = &s.standby.origin.Path
	}
	return report, true
}

func (s *session) probe() {
	s.mu.Lock()
	connections := []*connection{s.current, s.standby}
	s.mu.Unlock()
	for _, c := range connections {
		if c != nil {
			c.probe()
		}
	}
}

// rename is called when the device got another name.
func (s *session) rename(name string) {
	s.mu.Lock()
	same := s.name == name
	s.name = name
	s.mu.Unlock()
	if !same {
		s.send(js.Value(js.Stringify(struct {
			Type string `json:"type"`
			Name string `json:"name"`
		}{"renamed", name})))
	}
}

// receive handles a message of the device. Only the session's own connection says something, and the
// standby no more than that it takes over.
func (s *session) receive(c *connection, message channel.Message) {
	s.turn.Lock()
	defer s.turn.Unlock()
	s.mu.Lock()
	isCurrent, isStandby, stage := c == s.current, c == s.standby, s.stage
	s.mu.Unlock()
	if stage != open && stage != away || !isCurrent && !isStandby {
		return
	}
	if message.Text == nil {
		if isCurrent && !s.pages.Bytes(message.Stream, message.Data) {
			s.uploads.Bytes(message.Stream, message.Data)
		}
		return
	}
	m := read(message.Text)
	if m.kind == "standby.promote" && s.version >= protocol.Keepalive {
		if received, ok := protocol.ReadPromote(message.Text); ok {
			// Also on its own connection, when it could not move to another.
			if !s.moveTo(c, received, false) {
				s.server.Log("info", "Device "+s.device+"'s standby could not take over")
				s.end()
			}
			return
		}
	}
	if isCurrent {
		s.handle(m)
	}
}
