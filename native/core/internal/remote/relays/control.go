package relays

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/kettuai/kettu/native/core/internal/remote/relay"
	"github.com/kettuai/kettu/native/core/internal/remote/wire"
)

const (
	// The wait after a try that failed doubles from the first to the longest. After a refusal it is
	// always refusedWait.
	firstWait   = 500 * time.Millisecond
	longestWait = 30 * time.Second
	refusedWait = 30 * time.Second
	// A host that another copy replaced this many times within conflictIn waits for the user.
	conflicts  = 3
	conflictIn = 10 * time.Minute

	// openFor is how long a pinned relay has to open a socket, and signInFor how long all of it may take.
	openFor   = 15 * time.Second
	signInFor = 20 * time.Second
	// staleAfter is how old a try is that the computer's sleep has ended.
	staleAfter = 10 * time.Second
	acceptFor  = 10 * time.Second

	pingEvery = 30 * time.Second
	pongFor   = 10 * time.Second
	// samples is how many round trips the median is of.
	samples = 5
	// mostRTT is a round trip that says more of this computer than of the way.
	mostRTT = time.Minute
)

// control is one relay this computer signs in to. All of it is guarded by the host's lock.
type control struct {
	host       *Host
	region     relay.Region
	connection Connection

	ctx context.Context
	// end is for good. The devices that came through the relay go too.
	stop context.CancelFunc
	// look has the goroutine look again at what follows.
	look chan struct{}
	// until is when it tries again.
	until    time.Time
	failures int
	replaced []time.Time
	// counted is the day for which a failure was reported; one that goes on is reported once a day.
	counted string
	rtts    []int64

	link    *link
	devices map[*wire.Socket]bool
	// coming is how many devices are not connected yet.
	coming int

	leaving bool
	late    *time.Timer
}

// link is one socket of a control.
type link struct {
	*control
	ctx  context.Context
	fail context.CancelCauseFunc
	// began is when it was opened, by the clock on the wall.
	began time.Time
	conn  *websocket.Conn
	ready bool
	// token is the one the relay has.
	token string

	// timer asks after the relay, or ends the link that gave no answer. pinged is when the ping went out
	// that waits for its answer.
	timer  *time.Timer
	pinged time.Time
	// fresh has the next round trip take the place of all before, for those who wait for measured.
	fresh    bool
	measured chan struct{}

	// renewing is held while the relay is told the host's token.
	renewing sync.Mutex
	// telling is held while the relay is told the profile. lists tells whether it takes one, once known.
	telling sync.Mutex
	lists   *bool
	profile *relay.Profile
}

func newControl(h *Host, region relay.Region) *control {
	c := &control{host: h, region: region, connection: Connection{State: Connecting},
		look: make(chan struct{}, 1), devices: map[*wire.Socket]bool{}}
	c.ctx, c.stop = context.WithCancel(h.ctx)
	go c.run()
	return c
}

func (c *control) wake() {
	select {
	case c.look <- struct{}{}:
	default:
	}
}

func (c *control) set(connection Connection) {
	c.connection = connection
	c.host.changed()
}

// retry tries now, unless the relay is connected or being tried.
func (c *control) retry() {
	c.replaced, c.failures, c.until = nil, 0, time.Time{}
	if c.link == nil {
		c.set(Connection{State: Connecting})
		c.wake()
	}
}

// renew is called when the host has another token.
func (c *control) renew() {
	switch {
	case c.link == nil:
		if c.connection.State != Conflict {
			c.retry()
		}
	case c.link.ready:
		go c.link.tellToken()
	}
}

func (c *control) resume() {
	switch {
	case c.host.token == "" || c.connection.State == Conflict:
	case c.link == nil:
		c.retry()
	case c.link.ready:
		c.link.ping()
	case time.Now().Round(0).Sub(c.link.began) >= staleAfter:
		c.link.fail(errNoAnswer)
	}
}

// rtt is the median of the last round trips.
func (c *control) rtt() *int64 {
	if len(c.rtts) == 0 {
		return nil
	}
	sorted := slices.Sorted(slices.Values(c.rtts))
	return &sorted[(len(sorted)-1)/2]
}

// pause signs out.
func (c *control) pause() {
	c.hangUp()
	c.failures, c.counted, c.until = 0, "", time.Time{}
	c.set(Connection{State: Connecting})
}

func (c *control) end() {
	c.stay()
	c.hangUp()
	c.stop()
}

// hangUp ends the link, which then is none any more, and the devices'.
func (c *control) hangUp() {
	if c.link != nil {
		c.link.fail(nil)
		c.link = nil
	}
	for device := range c.devices {
		device.Close()
	}
}

func (c *control) leave() {
	c.leaving = true
	if c.alone() || c.link == nil {
		c.host.left(c)
		return
	}
	c.late = time.AfterFunc(leaveFor, func() {
		c.host.mu.Lock()
		defer c.host.mu.Unlock()
		if c.leaving {
			c.host.left(c)
		}
	})
}

// alone tells whether no device needs the relay.
func (c *control) alone() bool { return len(c.devices) == 0 && c.coming == 0 }

func (c *control) stay() {
	c.leaving = false
	if c.late != nil {
		c.late.Stop()
		c.late = nil
	}
}

// run signs in again and again, until the control ends.
func (c *control) run() {
	h := c.host
	for {
		h.mu.Lock()
		var l *link
		var wait <-chan time.Time
		if h.token != "" && c.connection.State != Conflict {
			if left := time.Until(c.until); left > 0 {
				wait = time.After(left)
			} else if c.ctx.Err() == nil {
				l = &link{control: c, began: time.Now().Round(0)}
				l.ctx, l.fail = context.WithCancelCause(c.ctx)
				c.link = l
			}
		}
		h.mu.Unlock()
		if l == nil {
			select {
			case <-c.look:
			case <-wait:
			case <-c.ctx.Done():
				return
			}
			continue
		}
		err := l.serve()
		h.mu.Lock()
		if c.link == l {
			c.link = nil
			l.ended(err)
		}
		h.mu.Unlock()
	}
}

var (
	errNoAnswer    = errors.New(NoAnswer)
	errUnreachable = errors.New(Unreachable)
	errMisread     = errors.New(Closed)
)

// serve opens the socket and reads what the relay says, until either side closes it.
func (l *link) serve() (err error) {
	h := l.host
	defer func() {
		// What this side ended counts as that, whatever came of it.
		if cause := context.Cause(l.ctx); cause != nil {
			err = cause
		}
		l.fail(nil)
	}()
	late := time.AfterFunc(signInFor, func() { l.fail(errNoAnswer) })
	defer late.Stop()
	ctx, cancel := l.ctx, context.CancelFunc(func() {})
	if l.region.Pin != "" {
		ctx, cancel = context.WithTimeout(l.ctx, openFor)
	}
	conn, err := h.Net.Open(ctx, relay.SocketURL(l.region.URL, relay.HostPath(h.id)), l.region.Pin)
	cancel()
	if err != nil {
		return errUnreachable
	}
	defer func() { go conn.Close(websocket.StatusNormalClosure, "") }()
	conn.SetReadLimit(relay.MaxMessage)
	h.mu.Lock()
	l.conn = conn
	h.mu.Unlock()
	defer l.hush()
	for {
		kind, text, err := conn.Read(l.ctx)
		if err != nil {
			return err
		}
		if kind != websocket.MessageText {
			return errMisread
		}
		if string(text) == relay.Pong {
			l.answered()
			continue
		}
		what, value := relay.ReadToHost(text)
		if what == "" {
			return errMisread
		}
		if what == relay.Ready {
			late.Stop()
		}
		if err := l.told(what, value); err != nil {
			return err
		}
	}
}

func (l *link) told(what, value string) error {
	h := l.host
	h.mu.Lock()
	defer h.mu.Unlock()
	if l.ready {
		l.pingLater() // Whatever it says, it is there.
	}
	switch what {
	case relay.Challenge:
		if h.token == "" {
			return errMisread
		}
		l.token = h.token
		message := relay.SignIn(h.Key, l.region.URL, value, h.token)
		go l.say(message)
	case relay.Ready:
		if l.ready {
			break
		}
		l.ready = true
		l.failures, l.counted = 0, ""
		region := l.region
		h.mu.Then(func() { h.Connected(region, true) })
		l.set(Connection{State: Connected})
		// The first round trip is timed at once, and its answer not waited for.
		l.send()
		l.pingLater()
		go l.tellProfile()
	case relay.Incoming:
		if l.ready && !l.leaving {
			l.coming++
			go l.accept(value, l.region)
		}
	case relay.Drain:
		if l.ready {
			h.drained(l.region)
		}
	}
	return nil
}

// say sends the relay text. What cannot be sent is not missed: reading ends then too.
func (l *link) say(text []byte) { l.conn.Write(l.ctx, websocket.MessageText, text) }

func (l *link) send() {
	l.pinged = time.Now()
	go l.say([]byte(relay.Ping))
}

// ping asks whether the relay is there, and ends the link when it does not say so in time.
func (l *link) ping() {
	l.send()
	l.after(pongFor, func() { l.fail(errNoAnswer) })
}

func (l *link) pingLater() { l.after(pingEvery, l.ping) }

func (l *link) after(wait time.Duration, do func()) {
	if l.timer != nil {
		l.timer.Stop()
	}
	var timer *time.Timer
	timer = time.AfterFunc(wait, func() {
		l.host.mu.Lock()
		defer l.host.mu.Unlock()
		if l.timer == timer {
			do()
		}
	})
	l.timer = timer
}

// measure times the way now. What it gives is closed once that is known, or cannot be any more.
func (l *link) measure() <-chan struct{} {
	l.fresh = true
	if l.measured == nil {
		l.measured = make(chan struct{})
	}
	done := l.measured
	if l.pinged.IsZero() {
		l.ping()
	}
	return done
}

func (l *link) timed() {
	l.fresh = false
	if l.measured != nil {
		close(l.measured)
		l.measured = nil
	}
}

func (l *link) answered() {
	h := l.host
	h.mu.Lock()
	defer h.mu.Unlock()
	if l.ready {
		l.pingLater()
	}
	defer l.timed()
	if l.pinged.IsZero() {
		return
	}
	took := time.Since(l.pinged)
	l.pinged = time.Time{}
	if took > mostRTT {
		return
	}
	ms, region := took.Round(time.Millisecond).Milliseconds(), l.region
	if l.fresh {
		l.rtts = nil
	}
	l.rtts = append(l.rtts, ms)
	l.rtts = l.rtts[max(0, len(l.rtts)-samples):]
	h.mu.Then(func() { h.Measured(region, ms) })
	h.changed()
}

// hush ends all that waits for the relay.
func (l *link) hush() {
	l.host.mu.Lock()
	defer l.host.mu.Unlock()
	if l.timer != nil {
		l.timer.Stop()
		l.timer = nil
	}
	l.timed()
}

// tellToken has the relay go by the host's token.
func (l *link) tellToken() {
	h := l.host
	l.renewing.Lock()
	defer l.renewing.Unlock()
	h.mu.Lock()
	token := h.token
	told := token == "" || token == l.token
	if !told {
		l.token = token
	}
	h.mu.Unlock()
	if !told {
		l.say(relay.NewToken(token))
	}
}

// tellProfile tells the relay how the account's devices see this computer, when that changed. A host
// that was never listed says nothing.
func (l *link) tellProfile() {
	h := l.host
	if h.Profile == nil {
		return
	}
	l.telling.Lock()
	defer l.telling.Unlock()
	if h.Profile() == nil && l.profile == nil {
		return
	}
	if l.lists == nil {
		h.mu.Lock()
		region := l.region
		h.mu.Unlock()
		info, err := h.Net.Info(l.ctx, region.URL, region.Pin)
		if err != nil {
			return // It is asked again with the next change.
		}
		takes := slices.Contains(info.Features, relay.HostsFeature)
		l.lists = &takes
	}
	profile := h.Profile()
	if *l.lists && !reflect.DeepEqual(profile, l.profile) {
		l.profile = profile
		l.say(relay.SetProfile(profile))
	}
}

// accept opens the socket of a device that waits at the relay.
func (c *control) accept(token string, region relay.Region) {
	h := c.host
	ctx, cancel := context.WithTimeout(c.ctx, acceptFor)
	conn, err := h.Net.Open(ctx, relay.SocketURL(region.URL, relay.AcceptPath(h.id, token)), region.Pin)
	cancel()
	h.mu.Lock()
	c.coming--
	if err == nil {
		device := wire.WebSocket(conn, true)
		if c.ctx.Err() == nil && h.token != "" {
			c.devices[device] = true
			h.mu.Unlock()
			h.Accept(device, region.URL)
			h.mu.Lock()
			delete(c.devices, device)
		}
		device.Close()
	}
	if c.leaving && c.alone() {
		h.left(c)
	}
	h.mu.Unlock()
}

// ended decides what follows a link that is over.
func (l *link) ended(err error) {
	h, c := l.host, l.control
	switch {
	case c.ctx.Err() != nil || h.token == "":
		return // Nothing does, or a token.
	case c.leaving:
		h.left(c)
		return
	}
	code := int(websocket.CloseStatus(err))
	reason := relay.Refusal(code)
	switch {
	case err == errNoAnswer || err == errUnreachable || err == errMisread:
		reason = err.Error()
	case reason == "":
		reason = Closed
	}
	unauthorized := reason == relay.Refusal(4401)
	if unauthorized && l.token != h.token {
		c.retry() // There is a newer token already.
		return
	}
	if !l.ready {
		c.failed(reason)
	}
	now := time.Now().Round(0)
	wait, state := refusedWait, Retrying
	switch reason {
	case relay.Refusal(4409):
		c.replaced = slices.DeleteFunc(append(c.replaced, now), func(at time.Time) bool { return now.Sub(at) >= conflictIn })
		if len(c.replaced) >= conflicts {
			h.mu.Then(func() { h.Log("warn", "Another copy of Kettu signs in to the relay as this host") })
			c.set(Connection{State: Conflict})
			return
		}
	case relay.Refusal(4401):
		token := l.token
		h.mu.Then(func() { h.Unauthorized(token) })
		state = Refused
	case relay.Refusal(4429):
		state = Refused
	default:
		wait = min(longestWait, firstWait<<min(c.failures, 10))
		c.failures++
	}
	c.until = time.Now().Add(wait)
	c.set(Connection{state, reason})
}

// failed is for a try that came to nothing.
func (c *control) failed(reason string) {
	h, region := c.host, c.region
	if reason == relay.Refusal(4409) {
		return
	}
	if day := time.Now().Format(time.DateOnly); c.counted != day {
		c.counted = day
		h.mu.Then(func() { h.Connected(region, false) })
	}
	if reason == Unreachable || reason == NoAnswer {
		h.mu.Then(h.Failed)
	}
}
