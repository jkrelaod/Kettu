// Package relays keeps this computer signed in to its relays, as the host that devices ask for there.
// It has one socket open to each, over which the relay tells of devices, and opens another for every
// one of them. From then on that is a connection like any other.
package relays

import (
	"cmp"
	"context"
	"crypto/ed25519"
	"maps"
	"reflect"
	"slices"
	"time"

	"github.com/kettuai/kettu/native/core/internal/remote/later"
	"github.com/kettuai/kettu/native/core/internal/remote/reach"
	"github.com/kettuai/kettu/native/core/internal/remote/relay"
	"github.com/kettuai/kettu/native/core/internal/remote/state"
	"github.com/kettuai/kettu/native/core/internal/remote/wire"
)

const (
	// regionsEvery is how often the main relay is asked for its regions.
	regionsEvery = 6 * time.Hour
	// leaveFor is how long a relay that is left keeps the devices that came through it.
	leaveFor = 10 * time.Minute
	// DrainedFor is how long a relay is passed over that said it is being emptied. One emptied for good
	// is gone from the list by then.
	DrainedFor = 2 * time.Minute
)

// Kind is which relays a Host signs in to.
type Kind int

const (
	// Listed has those of a plan, or without one those the main relay lists.
	Listed Kind = iota
	// Planned has those of a plan alone.
	Planned
	// Own has the one that the owner runs.
	Own
)

// Options are what a Host works with. But for Accept and Profile, its functions are called one at a time.
// All of them may ask the Host anything.
type Options struct {
	Kind Kind
	// Main is the origin of the main relay, or of the owner's.
	Main string
	// Relay is the owner's relay, for the kind Own.
	Relay relay.Region
	Key   ed25519.PrivateKey
	Net   *reach.Net
	// Accept has the connection of a device and returns when it is over. It is called in a goroutine of
	// its own.
	Accept func(wire *wire.Socket, origin string)
	// Profile is how the account's devices see this computer, nil while they may not.
	Profile func() *relay.Profile
	// Changed is called when Status or Legs give something else.
	Changed func()
	// Drained is for a relay that is being emptied, and Failed for one that was not reached: reasons to
	// look for others.
	Drained, Failed func()
	// Connected counts a try to sign in, and Measured a round trip, for the day's report.
	Connected func(region relay.Region, ok bool)
	Measured  func(region relay.Region, ms int64)
	// Unauthorized is for a token that a relay refused.
	Unauthorized func(token string)
	Log          state.Log
}

// Connection is how a relay is doing.
type Connection struct {
	State string `json:"state"`
	// Error is why the last try ended, for Retrying and Refused.
	Error string `json:"error,omitzero"`
}

// The states of a connection.
const (
	Connecting = "connecting"
	Connected  = "connected"
	// Retrying waits to try again.
	Retrying = "retrying"
	// Conflict is for a key with which another copy of Kettu signs in too. Only Retry tries again.
	Conflict = "conflict"
	// Refused is for a token or key that the relay does not take. It is tried again later.
	Refused = "refused"
)

// Why a try ended, beside what relay.Refusal says.
const (
	Unreachable = "unreachable"
	Closed      = "closed"
	NoAnswer    = "no_answer"
)

// Status is a relay and how it is doing.
type Status struct {
	relay.Region
	Connection Connection `json:"connection"`
	// RTT is the round trip in milliseconds, once it is known.
	RTT *int64 `json:"rtt,omitzero"`
}

// Leg is a relay this computer is signed in to, with the round trip.
type Leg struct {
	relay.Region
	RTT *int64
}

// Host is the relays of one kind.
type Host struct {
	Options
	id string

	ctx  context.Context
	stop context.CancelFunc

	mu    later.Mutex
	token string
	// controls are in order, and leaving are those that only stay for their devices.
	controls []*control
	leaving  map[*control]bool
	listed   []relay.Region
	plan     []relay.Region
	// draining tells until when a relay is passed over.
	draining map[string]time.Time
	again    *time.Timer
}

// New is a Host that signs in once it has a token.
func New(options Options) *Host {
	h := &Host{Options: options, id: relay.HostID(options.Key.Public().(ed25519.PublicKey)),
		leaving: map[*control]bool{}, draining: map[string]time.Time{}}
	h.ctx, h.stop = context.WithCancel(context.Background())
	switch options.Kind {
	case Own:
		h.plan = []relay.Region{options.Relay}
	case Planned:
		h.plan = []relay.Region{}
	case Listed:
		go h.readRegions()
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.apply()
	return h
}

func (h *Host) changed() { h.mu.Then(h.Changed) }

// Status is every relay in order.
func (h *Host) Status() []Status {
	h.mu.Lock()
	defer h.mu.Unlock()
	status := make([]Status, 0, len(h.controls))
	for _, c := range h.controls {
		status = append(status, Status{c.region, c.connection, c.rtt()})
	}
	return status
}

// Legs are the relays this computer is signed in to now.
func (h *Host) Legs() (legs []Leg) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, c := range h.controls {
		if c.connection.State == Connected {
			legs = append(legs, Leg{c.region, c.rtt()})
		}
	}
	return legs
}

// SetPlan has the host sign in to these relays; nil for those the main relay lists.
func (h *Host) SetPlan(plan []relay.Region) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.Kind == Own || h.ctx.Err() != nil || ((plan == nil) == (h.plan == nil) && reflect.DeepEqual(plan, h.plan)) {
		return
	}
	h.plan = plan
	h.apply()
}

// SetToken has the host sign in with this token, or sign out without one.
func (h *Host) SetToken(token string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ctx.Err() != nil || token == h.token {
		return
	}
	h.token = token
	if token == "" {
		for c := range h.leaving {
			c.end()
		}
		clear(h.leaving)
		for _, c := range h.controls {
			c.pause()
		}
		return
	}
	// A relay that is left keeps the token it has, which outlasts that. This one may be the account's
	// own, which no region may ever get.
	for _, c := range h.controls {
		c.renew()
	}
}

// ProfileChanged is called when Profile gives something else.
func (h *Host) ProfileChanged() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, c := range h.controls {
		if c.link != nil && c.link.ready {
			go c.link.tellProfile()
		}
	}
}

// Retry tries every relay now that is not connected.
func (h *Host) Retry() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, c := range h.controls {
		c.retry()
	}
}

// Resume is called when the computer was asleep: what was connected then may not be any more.
func (h *Host) Resume() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, c := range h.controls {
		c.resume()
	}
}

// Measure times the way to every relay, and returns once that is done.
func (h *Host) Measure() {
	h.mu.Lock()
	var left []<-chan struct{}
	for _, c := range h.controls {
		if c.link != nil && c.link.ready {
			left = append(left, c.link.measure())
		}
	}
	h.mu.Unlock()
	late := time.NewTimer(pongFor)
	defer late.Stop()
	for _, done := range left {
		select {
		case <-done:
		case <-late.C:
			return
		}
	}
}

// Stop signs out everywhere and ends the connections of the devices.
func (h *Host) Stop() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.stop()
	if h.again != nil {
		h.again.Stop()
	}
	for _, c := range h.controls {
		c.end()
	}
	for c := range h.leaving {
		c.end()
	}
	clear(h.leaving)
	h.mu.Forget()
}

func (h *Host) readRegions() {
	for {
		info, err := h.Net.Info(h.ctx, h.Main, "")
		if h.ctx.Err() != nil {
			return
		}
		if err != nil {
			h.Log("warn", "Cannot read the relay regions: "+err.Error())
		} else {
			h.mu.Lock()
			h.listed = info.Regions
			if slices.Contains(info.Features, relay.TokensFeature) {
				// Its regions are in the signed list, which the plan brings. The account's own token is for
				// the main relay alone.
				h.listed = nil
			}
			h.apply()
			h.mu.Unlock()
		}
		select {
		case <-time.After(regionsEvery):
		case <-h.ctx.Done():
			return
		}
	}
}

// apply signs in to each relay there is to be, and leaves the others.
func (h *Host) apply() {
	if h.ctx.Err() != nil {
		return
	}
	now := time.Now()
	maps.DeleteFunc(h.draining, func(_ string, until time.Time) bool { return !until.After(now) })
	if h.again != nil {
		h.again.Stop()
		h.again = nil
	}
	if len(h.draining) > 0 {
		next := slices.MinFunc(slices.Collect(maps.Values(h.draining)), time.Time.Compare)
		h.again = time.AfterFunc(next.Sub(now), func() {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.apply()
		})
	}
	wanted := h.plan
	if wanted == nil {
		wanted = relay.List(h.Main, h.listed)
	}
	main := relay.Origin(h.Main)
	var controls []*control
	same := true
	for _, region := range wanted {
		if _, drains := h.draining[region.URL]; drains && (h.Kind == Planned || region.URL != main) {
			continue
		}
		if len(controls) == relay.MaxRegions {
			break
		}
		// Another pin makes it another relay: the socket was let through by the old one.
		is := func(c *control) bool { return c.region.URL == region.URL && c.region.Pin == region.Pin }
		var c *control
		if at := slices.IndexFunc(h.controls, is); at >= 0 {
			c = h.controls[at]
		} else {
			for left := range h.leaving {
				if is(left) {
					c = left
					delete(h.leaving, c)
					c.stay()
				}
			}
		}
		if c == nil {
			c = newControl(h, region)
		}
		if at := len(controls); at >= len(h.controls) || h.controls[at] != c || !shownAs(c.region, region) {
			same = false
		}
		c.region = region
		controls = append(controls, c)
	}
	if same && len(controls) == len(h.controls) {
		return
	}
	before := h.controls
	h.controls = controls
	for _, c := range before {
		if !slices.Contains(controls, c) {
			h.leaving[c] = true
			c.leave()
		}
	}
	h.changed()
}

// shownAs tells whether two are the same relay under the same name.
func shownAs(a, b relay.Region) bool {
	return cmp.Or(cmp.Compare(a.ID, b.ID), cmp.Compare(a.Name, b.Name), cmp.Compare(a.Group, b.Group)) == 0 &&
		maps.Equal(a.Names, b.Names)
}

// drained is for a relay that said it is being emptied. It is left once its devices are gone.
func (h *Host) drained(region relay.Region) {
	if region.URL == relay.Origin(h.Main) {
		return
	}
	h.mu.Then(func() {
		h.Log("info", "Relay region "+region.ID+" is draining; signing in elsewhere")
		h.Drained()
	})
	h.draining[region.URL] = time.Now().Add(DrainedFor)
	h.apply()
}

// left ends a relay whose devices are gone, or that waited long enough for it.
func (h *Host) left(c *control) {
	if h.leaving[c] {
		delete(h.leaving, c)
		c.end()
		h.changed()
	}
}
