// Package push is the language of a host's notifications: what a device set for them, the envelopes
// that only it can open, and the requests that bring them to Apple's push service through a gateway
// or to that of a browser.
package push

import (
	"regexp"
	"slices"
	"strings"

	"github.com/kettuai/kettu/native/core/internal/js"
)

// The versions of the cards a phone shows on its lock screen, its Live Activities.
const (
	// Rich cards also say what runs, failed, ended or ran into a limit.
	Rich = 2
	// Background cards tell a reply whose background tasks still run from one that is done.
	Background = 3
	// Rows list what runs by bot and project.
	Rows = 4

	mostVersion = 100
)

const (
	mostFollows = 3
	mostMuted   = 500
	// MaxPath is the longest path of a project.
	MaxPath = 1024
)

// Device is what one device set, as it is stored with it. It is never changed, only replaced.
type Device struct {
	// Target is a phone's app, and Web a browser's subscription.
	Target  *Target `json:"target"`
	Web     *Kept   `json:"web,omitzero"`
	Choices Choices `json:"choices"`
	// Ends and Active are the host's own notes about cards that follow something, for the next start:
	// when one that is done goes away, and which ones were seen at work.
	Ends   []End    `json:"followEnds,omitempty"`
	Active []Follow `json:"followActive,omitempty"`
}

// Target is where Apple's push service finds a phone.
type Target struct {
	APNs  APNs  `json:"apns"`
	Cards Cards `json:"activity,omitzero"`
}

// APNs is the app on a phone.
type APNs struct {
	Token       string `json:"token"`
	Environment string `json:"environment"`
}

// Cards are the Live Activities of a phone.
type Cards struct {
	// Start starts a card, and Update reaches the one that is there.
	Start  string `json:"start,omitzero"`
	Update string `json:"update,omitzero"`
	// Version is the newest card the phone knows; 0 for one that knows only what waits.
	Version int64 `json:"version,omitzero"`
	// Key is an X25519 key that cards are sealed to in place of the device's.
	Key     string   `json:"key,omitzero"`
	Follows []Follow `json:"follows,omitempty"`
}

// Follow is a card that follows one thing on this host.
type Follow struct {
	Token   string  `json:"token"`
	Subject Subject `json:"subject"`
}

// End is when a card that follows something goes away.
type End struct {
	Token   string  `json:"token"`
	Subject Subject `json:"subject"`
	At      int64   `json:"endAt"`
	// Phase is how the work ended, done or failed.
	Phase string `json:"phase,omitzero"`
}

// Subject is what a card follows.
type Subject struct {
	Kind      string `json:"kind"`
	BotID     string `json:"botId,omitzero"`
	Path      string `json:"path,omitzero"`
	SessionID string `json:"sessionId,omitzero"`
	TaskID    string `json:"taskId,omitzero"`
}

// Name names the subject on this host.
func (s Subject) Name() string { return s.Kind + ":" + s.BotID + s.Path + s.SessionID + s.TaskID }

// Choices are what a device wants to hear.
type Choices struct {
	Permission bool `json:"permission"`
	TurnEnded  bool `json:"turnEnded"`
	Errors     bool `json:"errors"`
	Routines   bool `json:"routines"`
	Device     bool `json:"device"`
	// Limits and Progress are nil while the device says nothing of them.
	Limits   *bool `json:"planLimits,omitzero"`
	Progress *bool `json:"liveActivityProgress,omitzero"`
	// Away is to hear nothing while the user is at the desktop app.
	Away bool `json:"onlyAway"`
	// Details are titles and texts. Without them a notification says only which host needs the user.
	Details bool     `json:"details"`
	Muted   []string `json:"muted"`
}

// Default are the choices of a device that made none.
var Default = Choices{Permission: true, TurnEnded: true, Errors: true, Device: true, Away: true, Details: true}

// IsID tells whether text may be an id.
func IsID(text string) bool { return text != "" && js.Len(text) <= 200 }

// IsPath tells whether text may be the path of a project.
func IsPath(text string) bool {
	return text != "" && js.Len(text) <= MaxPath && !strings.Contains(text, "\x00")
}

var apnsToken = regexp.MustCompile(`^(?:[0-9a-f]{2})+$`)

// token reads a token of Apple's. They are 32 bytes today, and may grow.
func token(value js.Value) (string, bool) {
	text, _ := value.String()
	return text, len(text) >= 32 && len(text) <= 400 && apnsToken.MatchString(text)
}

func readSubject(value js.Value) (s Subject, ok bool) {
	said := value.Object()
	s.Kind, _ = said["kind"].String()
	switch s.Kind {
	case "bot":
		s.BotID, _ = said["botId"].String()
		return s, IsID(s.BotID)
	case "project":
		s.Path, _ = said["path"].String()
		return s, IsPath(s.Path)
	case "session":
		s.SessionID, _ = said["sessionId"].String()
		return s, IsID(s.SessionID)
	case "task":
		s.TaskID, _ = said["taskId"].String()
		return s, IsID(s.TaskID)
	}
	return s, false
}

// readFollows leaves out what is none, so that one bad entry does not cost a phone all it is sent. Each
// token and each subject counts once. allow may be nil.
func readFollows[T any](value js.Value, allow func(Follow) bool, form func(Follow, js.Object) (T, bool)) (all []T) {
	var seen []Follow
	for _, item := range value.Array() {
		if len(all) == mostFollows {
			break
		}
		said := item.Object()
		token, ok := token(said["token"])
		subject, ok2 := readSubject(said["subject"])
		follow := Follow{token, subject}
		if !ok || !ok2 || allow != nil && !allow(follow) {
			continue
		}
		made, ok := form(follow, said)
		if !ok || slices.ContainsFunc(seen, follow.clashes) {
			continue
		}
		seen, all = append(seen, follow), append(all, made)
	}
	return all
}

func (f Follow) clashes(with Follow) bool { return f.Token == with.Token || f.Subject == with.Subject }

func readTarget(value js.Value) *Target {
	said := value.Object()
	apns, cards := said["apns"].Object(), said["activity"]
	t := &Target{}
	var ok bool
	if t.APNs.Token, ok = token(apns["token"]); !ok {
		return nil
	}
	t.APNs.Environment, _ = apns["environment"].String()
	if t.APNs.Environment != "production" && t.APNs.Environment != "sandbox" {
		return nil
	}
	if !cards.Exists() {
		return t
	}
	if !cards.IsObject() && !cards.IsArray() {
		return nil
	}
	given := cards.Object()
	for name, into := range map[string]*string{"start": &t.Cards.Start, "update": &t.Cards.Update} {
		if value := given[name]; value.Exists() {
			if *into, ok = token(value); !ok {
				return nil
			}
		}
	}
	if version := given["version"]; version.Exists() {
		if t.Cards.Version, ok = version.SafeInteger(); !ok || t.Cards.Version < 1 || t.Cards.Version > mostVersion {
			return nil
		}
	}
	if key := given["key"]; key.Exists() {
		if t.Cards.Key, _ = key.String(); bytesOf(t.Cards.Key, 32) == nil {
			return nil
		}
	}
	t.Cards.Follows = readFollows(given["follows"], nil, func(f Follow, _ js.Object) (Follow, bool) { return f, true })
	return t
}

// over gives the choices with those of value in their place.
func (c Choices) over(value js.Value) (Choices, bool) {
	given := value.Object()
	if given == nil {
		return c, false
	}
	for name, into := range map[string]*bool{
		"permission": &c.Permission, "turnEnded": &c.TurnEnded, "errors": &c.Errors, "routines": &c.Routines,
		"device": &c.Device, "onlyAway": &c.Away, "details": &c.Details,
	} {
		if value := given[name]; value.Exists() {
			if *into = value.IsTrue(); !value.IsBool() {
				return c, false
			}
		}
	}
	for name, into := range map[string]**bool{"planLimits": &c.Limits, "liveActivityProgress": &c.Progress} {
		if value := given[name]; value.Exists() {
			if *into = new(value.IsTrue()); !value.IsBool() {
				return c, false
			}
		}
	}
	if muted := given["muted"]; muted.Exists() {
		list := muted.Array()
		if !muted.IsArray() || len(list) > mostMuted {
			return c, false
		}
		c.Muted = nil
		for _, item := range list {
			id, _ := item.String()
			if !IsID(id) {
				return c, false
			}
			if !slices.Contains(c.Muted, id) {
				c.Muted = append(c.Muted, id)
			}
		}
	}
	return c, true
}

// Read reads what is stored with a device, or gives nil.
func Read(value js.Value) *Device {
	said := value.Object()
	target, web := said["target"], said["web"]
	d := &Device{}
	if d.Target = readTarget(target); d.Target == nil && (!target.Exists() || !target.IsNull()) {
		return nil
	}
	if web.Exists() {
		if d.Web = readKept(web); d.Web == nil {
			return nil
		}
	}
	var ok bool
	if d.Choices, ok = Default.over(said["choices"]); !ok {
		return nil
	}
	d.Ends = readFollows(said["followEnds"], d.Target.follows, func(f Follow, said js.Object) (End, bool) {
		at, ok := said["endAt"].Number()
		phase, _ := said["phase"].String()
		if phase != "done" && phase != "failed" {
			phase = ""
		}
		return End{f.Token, f.Subject, js.Int64(at), phase}, ok && at >= 0 && at <= js.MaxSafe
	})
	d.Active = readFollows(said["followActive"], d.Target.follows, func(f Follow, _ js.Object) (Follow, bool) {
		return f, !slices.ContainsFunc(d.Ends, func(e End) bool { return f.clashes(Follow{e.Token, e.Subject}) })
	})
	return d
}

func (t *Target) follows(f Follow) bool { return t != nil && slices.Contains(t.Cards.Follows, f) }

// At gives the device with another target. Of the notes about cards, those stay whose card does.
func (d Device) At(target *Target) *Device {
	d.Target = target
	d.Ends = kept(d.Ends, func(e End) bool { return target.follows(Follow{e.Token, e.Subject}) })
	d.Active = kept(d.Active, func(f Follow) bool {
		return target.follows(f) && !slices.ContainsFunc(d.Ends, func(e End) bool { return f.clashes(Follow{e.Token, e.Subject}) })
	})
	return &d
}

// Without gives the target without a token of its cards that is gone.
func (t Target) Without(token string) *Target {
	if t.Cards.Start == token {
		t.Cards.Start = ""
	}
	if t.Cards.Update == token {
		t.Cards.Update = ""
	}
	t.Cards.Follows = kept(t.Cards.Follows, func(f Follow) bool { return f.Token != token })
	return &t
}

// Noting gives the device with the note that a card was seen at work, or with end, that it is done.
// Either takes the place of what was noted about the card before.
func (d Device) Noting(f Follow, end *End) *Device {
	d.Ends = kept(d.Ends, func(e End) bool { return !f.clashes(Follow{e.Token, e.Subject}) })
	d.Active = kept(d.Active, func(other Follow) bool { return !f.clashes(other) })
	if end != nil {
		d.Ends = append(d.Ends, *end)
	} else {
		d.Active = append(d.Active, f)
	}
	return &d
}

// Forgetting gives the device without the notes about the card of this token.
func (d Device) Forgetting(token string) *Device {
	d.Ends = kept(d.Ends, func(e End) bool { return e.Token != token })
	d.Active = kept(d.Active, func(f Follow) bool { return f.Token != token })
	return &d
}

// kept copies what stays of a list, and is nil when nothing does.
func kept[T any](list []T, stays func(T) bool) (left []T) {
	for _, item := range list {
		if stays(item) {
			left = append(left, item)
		}
	}
	return left
}

// Reachable tells whether anything can be sent to the device.
func (d *Device) Reachable() bool { return d.Target != nil || d.Web != nil }

// Knows tells whether the phone's cards are of this version or newer.
func (d *Device) Knows(version int64) bool {
	return d.Target != nil && d.Target.Cards.Version >= version
}

// Shows tells whether the phone's cards are of this version, and say more than what needs the user.
func (d *Device) Shows(version int64) bool {
	return d.Knows(version) && (d.Choices.Progress == nil || *d.Choices.Progress)
}

// Reader is the device as what it is sent is sealed to it. key is its own.
func (d *Device) Reader(key []byte) Reader {
	r := Reader{Key: key, Card: key, Details: d.Choices.Details, Rows: d.Shows(Rows)}
	if d.Target != nil {
		if card := bytesOf(d.Target.Cards.Key, 32); card != nil {
			r.Card = card
		}
	}
	return r
}

// Update is what a device asks to change.
type Update struct {
	target, web bool
	to          *Target
	// Web is a browser's new subscription.
	Web     *Subscription
	choices js.Value
}

// ReadUpdate reads what a device sent, or gives nil.
func ReadUpdate(value js.Value) *Update {
	said := value.Object()
	target, web := said["target"], said["web"]
	u := &Update{target: target.Exists(), web: web.Exists(), choices: said["choices"]}
	if said == nil && !value.IsArray() {
		return nil
	}
	if u.to = readTarget(target); u.target && !target.IsNull() && u.to == nil {
		return nil
	}
	if u.Web = readSubscription(web); u.web && !web.IsNull() && u.Web == nil {
		return nil
	}
	if _, ok := Default.over(u.choices); u.choices.Exists() && !ok {
		return nil
	}
	return u
}

// Of gives the device as it is with the update, which may be its first. web is the new subscription as
// it is kept.
func (u *Update) Of(before *Device, web *Kept) *Device {
	d := Device{Choices: Default}
	if before != nil {
		d = *before
	}
	target := d.Target
	if u.target {
		target = u.to
	}
	if u.web {
		d.Web = web
	}
	d.Choices, _ = d.Choices.over(u.choices)
	return d.At(target)
}
