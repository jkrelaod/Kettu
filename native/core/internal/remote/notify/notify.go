// Package notify tells paired devices what needs their user while they are away: a request that waits, a
// turn that ended out of view, one that failed, a routine's run. Phones hear it through Apple's push
// service, and browsers through theirs. What a device chose decides what it hears, a session it shows
// tells it itself, and while the user is at the desktop app, a device that wants so is left alone. What
// no longer applies is taken back. A phone also has cards on its lock screen, one for what goes on here
// and up to three that each follow one thing.
package notify

import (
	"context"
	"crypto/ed25519"
	"slices"
	"sync"
	"time"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/devices"
	"github.com/kettuai/kettu/native/core/internal/remote/push"
	"github.com/kettuai/kettu/native/core/internal/remote/reach"
	"github.com/kettuai/kettu/native/core/internal/remote/relay"
	"github.com/kettuai/kettu/native/core/internal/remote/rpc"
	"github.com/kettuai/kettu/native/core/internal/remote/state"
	"github.com/kettuai/kettu/native/core/internal/remote/texts"
)

// Connected tells what the devices do that are connected now, as the server does. It may not call the
// center while it holds what it needs to answer.
type Connected interface {
	// Showing tells whether the device has the session in front, and Foreground whether the device is.
	Showing(device, session string) bool
	Foreground(device string) bool
	// Focused lists the sessions it showed last, also while it is away.
	Focused(device string) []string
	Say(device string, message js.Value)
}

// Net sends a request, as reach.Net does.
type Net interface {
	Ask(ctx context.Context, method, url, pin, body string, pairs ...string) (*reach.Answer, error)
}

// Options are what a center needs.
type Options struct {
	Devices *devices.Store
	Server  Connected
	// Host is this host, whose name HostName gives.
	ID       string
	Key      ed25519.PrivateKey
	HostName func() string
	// Safe is for the secrets of browsers, and Gateway the origin of the way to Apple's push service.
	Safe    *push.Safe
	Gateway string
	Net     Net
	Texts   *texts.Texts
	Log     state.Log
	// Delivered logs how long a push took to be taken.
	Delivered func(level, text string, fields any)
}

const (
	// mergeFor is how long a notification waits for a newer one of the same subject, and settleFor how
	// long the cards wait for the next change. What notifies goes first.
	mergeFor  = time.Second
	settleFor = mergeFor + 10*time.Millisecond
	// late is when a turn that ended is no longer told of, and catchUp the same for one that ended while
	// the user was at the desktop app.
	late    = 15 * time.Minute
	catchUp = 5 * time.Minute
)

// deviceAsks is the subject of a device of the account that asks to be added.
const deviceAsks = "device-request"

type presence int

const (
	unknown presence = iota // A host without windows cannot tell.
	present
	absent
)

// Center decides what each device hears, and sends it.
type Center struct {
	Options

	mu      sync.Mutex
	stopped bool
	devices map[string]*device
	user    presence
	// access is the account's token, "" while there is none, and signedOut for a user without account.
	access    string
	signedOut bool
	// silent says that the log has why nothing is sent.
	silent bool

	waiting []waits
	// asked are the sessions by when a request of them last came, the newest last.
	asked []string
	// open is what a device may still need to hear, by its subject, and requests all of the requests
	// that wait, by their session and the oldest first.
	open     map[string]*attention
	requests map[string][]*attention
	// request is the one of a device that asks to be added of which the others were told.
	request int64

	// news is a list of what goes on that nobody needed to read yet.
	news     js.Value
	activity *activity
	expiry   *time.Timer

	// ends wait for an access token, the oldest first.
	ends     []*entry
	endsLate *time.Timer
}

// device is what is known of one.
type device struct {
	id string
	// read is what it set, as raw has it.
	raw  js.Value
	read *push.Device

	// told is what its notification of each subject is about, and merging those about to go out.
	told    map[string]told
	merging map[string]*merging
	asked   bool // It was told of a device that asks to be added.

	card    *card
	follows map[string]*followed
	// settle is for a change of its cards, and again for a moment at which its card changes by itself.
	settle, again *time.Timer

	phone, browser lane
	// withdrawn are the notifications a browser has to take away itself, since a push cannot.
	withdrawn []withdrawn
}

type told struct{ kind, request string }

type merging struct {
	of    *attention
	timer *time.Timer
}

type withdrawn struct{ subject, tag string }

// New makes a center.
func New(options Options) *Center {
	c := &Center{Options: options, devices: map[string]*device{}, open: map[string]*attention{}, requests: map[string][]*attention{}, request: -1}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, d := range c.all() {
		c.restore(d)
	}
	return c
}

func now() int64 { return time.Now().UnixMilli() }

// after has f called with the lock held, unless the timer is stopped before.
func (c *Center) after(timer **time.Timer, wait time.Duration, f func()) {
	halt(timer)
	var mine *time.Timer
	mine = time.AfterFunc(max(0, wait), func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if *timer == mine && !c.stopped {
			*timer = nil
			f()
		}
	})
	*timer = mine
}

func halt(timer **time.Timer) {
	if *timer != nil {
		(*timer).Stop()
		*timer = nil
	}
}

// device gives what is known of a device, and set what it set, nil when that is nothing.
func (c *Center) device(id string) *device {
	d := c.devices[id]
	if d == nil {
		d = &device{id: id, told: map[string]told{}, merging: map[string]*merging{}, follows: map[string]*followed{}}
		c.devices[id] = d
	}
	return d
}

func (c *Center) set(d *device) *push.Device {
	raw := c.Devices.Push(d.id)
	if len(raw) == 0 {
		d.raw, d.read = nil, nil
	} else if len(raw) != len(d.raw) || &raw[0] != &d.raw[0] {
		d.raw, d.read = raw, push.Read(raw)
	}
	return d.read
}

func (c *Center) keep(d *device, set *push.Device) {
	d.raw, d.read = js.Value(js.Stringify(set)), set
	c.Devices.SetPush(d.id, d.raw)
}

// all lists the devices that set something.
func (c *Center) all() (all []*device) {
	for _, known := range c.Devices.List() {
		if d := c.device(known.ID); c.set(d) != nil {
			all = append(all, d)
		}
	}
	return all
}

// held tells whether a device is left alone since the user is at the desktop app.
func (c *Center) held(choices push.Choices) bool { return choices.Away && c.user == present }

// showsItself tells whether a browser shows what the host tells it, as a page in view does. A push is
// for one that is not.
func (c *Center) showsItself(d *device, set *push.Device) bool {
	return set.Web != nil && set.Target == nil && c.Server.Foreground(d.id)
}

// Get answers what a device set.
func (c *Center) Get(id string) js.Value {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state(c.device(id))
}

func (c *Center) state(d *device) js.Value {
	type target struct {
		APNs    bool  `json:"apns"`
		Start   bool  `json:"activityStart"`
		Update  bool  `json:"activityUpdate"`
		Version int64 `json:"activityVersion,omitzero"`
		Key     bool  `json:"activityKey"`
		Follows int   `json:"activityFollows"`
	}
	type web struct {
		Endpoint  string   `json:"endpoint"`
		Withdrawn []string `json:"withdrawn"`
	}
	type host struct {
		ID  string `json:"id"`
		Key string `json:"key"`
	}
	said := struct {
		Choices  push.Choices `json:"choices"`
		Target   target       `json:"target"`
		Web      *web         `json:"web"`
		SignedIn bool         `json:"signedIn"`
		Host     host         `json:"host"`
	}{Choices: push.Default, SignedIn: c.access != "", Host: host{c.ID, relay.Encode(c.Key.Public().(ed25519.PublicKey))}}
	if set := c.set(d); set != nil {
		said.Choices = set.Choices
		if set.Target != nil {
			cards := set.Target.Cards
			said.Target = target{true, cards.Start != "", cards.Update != "", cards.Version, cards.Key != "", len(cards.Follows)}
		}
		if set.Web != nil {
			said.Web = &web{Endpoint: set.Web.Endpoint}
			for _, w := range d.withdrawn {
				said.Web.Withdrawn = append(said.Web.Withdrawn, w.tag)
			}
		}
	}
	return js.Value(js.Stringify(said))
}

// Set changes what a device set, and answers what that is then.
func (c *Center) Set(id string, params js.Value) (js.Value, *rpc.Error) {
	update := push.ReadUpdate(params)
	if update == nil {
		return nil, &rpc.Error{Code: "invalid_params", Message: "The target or the choices are not ones"}
	}
	if update.Web != nil && !update.Web.Usable() {
		return nil, &rpc.Error{Code: "invalid_params", Message: "The subscription keys are not ones"}
	}
	said, failed := c.change(id, update)
	c.Devices.Flush()
	return said, failed
}

func (c *Center) change(id string, update *push.Update) (js.Value, *rpc.Error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.Devices.Get(id); !ok {
		return nil, c.Texts.Error("not_found", "remote.notPaired")
	}
	d := c.device(id)
	before := c.set(d)
	var web *push.Kept
	if update.Web != nil {
		web = c.Safe.Keep(id, update.Web)
	}
	after := update.Of(before, web)
	if endpoint(before) != endpoint(after) {
		d.withdrawn = nil // A new subscription shows none of the notifications of the old one.
	}
	c.keep(d, after)
	c.pruneEnds(d, after)
	c.changed()
	return c.state(d), nil
}

func endpoint(set *push.Device) string {
	if set == nil || set.Web == nil {
		return ""
	}
	return set.Web.Endpoint
}

// Forget drops all that is known of a device that was removed.
func (c *Center) Forget(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	d := c.devices[id]
	if d == nil {
		return
	}
	delete(c.devices, id)
	halt(&d.settle)
	halt(&d.again)
	for _, m := range d.merging {
		halt(&m.timer)
	}
	clear(d.merging)
	for _, f := range d.follows {
		f.halt()
	}
	clear(d.follows)
	d.card = nil
	c.ends = slices.DeleteFunc(c.ends, func(e *entry) bool { return e.job.to == d })
	c.expireEnds()
}

// Changed is called when a device is not in front any more, or shows something else.
func (c *Center) Changed() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.changed()
}

// Access gives the account's token, "" while there is none. The ends of cards that waited for it go out.
func (c *Center) Access(token string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.access = token; token != "" {
		c.sendEnds()
	}
}

// Account says whether there is an account now, or another than before.
func (c *Center) Account(signedOut bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.signedOut = signedOut
	c.dropEnds()
}

// Stop ends it. What waits is dropped.
func (c *Center) Stop() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stopped = true
	halt(&c.expiry)
	halt(&c.endsLate)
	c.ends = nil
	for _, d := range c.devices {
		halt(&d.settle)
		halt(&d.again)
		for _, m := range d.merging {
			halt(&m.timer)
		}
		for _, f := range d.follows {
			f.halt()
		}
		for _, l := range []*lane{&d.phone, &d.browser} {
			l.queue = nil
			if l.active != nil {
				l.active.cancel()
			}
		}
	}
}
