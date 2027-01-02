package notify

import (
	"cmp"
	"reflect"
	"slices"
	"time"

	"github.com/kettuai/kettu/native/core/internal/remote/push"
)

// A card whose work is done says so for a while, and then goes away.
const doneFor = 10 * time.Minute

// followed is a card that follows something.
type followed struct {
	push.Follow
	// active says that it was seen at work. What only rests is never done.
	active bool
	// shows is what was sent last, nil for what has to be sent again, and at when. restored is for a card
	// that said how its work ended before this host started.
	shows    *push.Event
	at       int64
	restored bool
	// It goes away at endAt, and until then shows final, with endPhase for how the work ended, Done or
	// WentWrong. That was at endedAt.
	endAt    int64
	endPhase string
	endedAt  int64
	final    *push.Event

	again, over *time.Timer
}

func (f *followed) halt() {
	halt(&f.again)
	halt(&f.over)
}

// restore takes up the cards that the notes of a device tell of.
func (c *Center) restore(d *device) {
	set := c.set(d)
	for _, e := range set.Ends {
		f := &followed{Follow: push.Follow{Token: e.Token, Subject: e.Subject}, active: true, restored: true,
			endAt: e.At, endPhase: cmp.Or(e.Phase, push.Done), endedAt: max(0, e.At-doneFor.Milliseconds())}
		d.follows[f.Token] = f
		// Work that goes on again says so at once, and keeps a card whose time is over.
		c.overIn(d, f, max(mergeFor, f.left()))
	}
	for _, of := range set.Active {
		if d.follows[of.Token] == nil {
			d.follows[of.Token] = &followed{Follow: of, active: true}
		}
	}
}

// left is how long the card has before it goes away.
func (f *followed) left() time.Duration { return time.Duration(f.endAt-now()) * time.Millisecond }

func (c *Center) overIn(d *device, f *followed, wait time.Duration) {
	c.after(&f.over, wait, func() { c.over(d, f) })
}

// follow brings the cards of a device that follow something up to what goes on.
func (c *Center) follow(d *device) {
	var follows []push.Follow
	if set := c.set(d); set != nil && set.Target != nil {
		follows = set.Target.Cards.Follows
	}
	for token, f := range d.follows {
		if !slices.Contains(follows, f.Follow) {
			f.halt()
			delete(d.follows, token)
			c.cancel(d, followKey(token))
			c.cancel(d, endKey(token))
		}
	}
	for _, of := range follows {
		f := d.follows[of.Token]
		if f == nil {
			f = &followed{Follow: of}
			d.follows[of.Token] = f
		}
		c.show(d, f)
	}
}

func atWork(e *push.Event) bool {
	return e != nil && (e.Phase == push.Working || e.Phase == push.NeedsYou || e.Phase == push.InBackground)
}

// show brings one card up to what goes on.
func (c *Center) show(d *device, f *followed) {
	a, now := c.doing(), now()
	if a == nil {
		if f.endAt > now {
			c.overIn(d, f, f.left())
		} else if f.endAt != 0 {
			c.over(d, f)
		}
		return
	}
	// The app in front changes its cards itself. What they show once it is away is not known here.
	front := c.Server.Foreground(d.id)
	shows, at := c.look(a, f.Subject, f.active)
	switch {
	case shows == nil:
		f.halt()
		if front {
			c.unshown(d, f)
			f.endAt, f.endedAt, f.final = 0, 0, nil
			return
		}
		c.finish(d, f, cmp.Or(f.endPhase, push.Resting))
		return
	case atWork(shows):
		if !f.active || f.endAt != 0 {
			c.note(d, f, nil)
		}
		if f.endAt != 0 {
			halt(&f.over)
			c.cancel(d, endKey(f.Token))
		}
		f.active, f.restored = true, false
		f.endAt, f.endPhase, f.endedAt, f.final = 0, "", 0, nil
		if front {
			c.unshown(d, f)
			return
		}
		refresh := backgroundEvery - time.Duration(now-cmp.Or(f.at, now))*time.Millisecond
		background := shows.Phase == push.InBackground
		if reflect.DeepEqual(f.shows, shows) && (!background || refresh > 0) {
			if background {
				c.showIn(d, f, refresh)
			}
			return
		}
		if wait := runningEvery - time.Duration(now-f.at)*time.Millisecond; wait > 0 && sameWork(f.shows, shows) {
			c.showIn(d, f, wait)
			return
		}
		c.say(d, f, shows)
		if background {
			c.showIn(d, f, backgroundEvery)
		}
		return
	case shows.Phase == push.Resting && !f.active && f.endAt == 0:
		return
	}

	// The work is over. One that failed stays so until something succeeds after it.
	failed := shows.Phase == push.WentWrong
	newer := !failed && f.endPhase == push.WentWrong && f.endedAt != 0 && at > f.endedAt
	was := f.endPhase
	if failed {
		f.endPhase = push.WentWrong
	} else if newer || was == "" {
		f.endPhase = push.Done
	}
	if at != 0 {
		f.endedAt = at
	}
	if f.endAt == 0 || newer {
		f.endAt, f.final = now+doneFor.Milliseconds(), nil
		c.note(d, f, &push.End{Token: f.Token, Subject: f.Subject, At: f.endAt, Phase: f.endPhase})
	} else if f.endPhase != was {
		c.note(d, f, &push.End{Token: f.Token, Subject: f.Subject, At: f.endAt, Phase: f.endPhase})
	}
	f.active = true
	if now >= f.endAt {
		if front {
			c.unshown(d, f)
			return
		}
		c.finish(d, f, f.endPhase)
		return
	}
	final := *shows
	if !failed && f.final != nil {
		final = *f.final
	}
	final.Phase = f.endPhase
	f.final = &final
	c.overIn(d, f, f.left())
	switch {
	case front:
		c.unshown(d, f)
	case f.restored && f.endPhase == was && !newer, reflect.DeepEqual(f.shows, f.final):
	default:
		c.say(d, f, f.final)
	}
}

// unshown has a card sent again once its app is away.
func (c *Center) unshown(d *device, f *followed) {
	halt(&f.again)
	c.cancel(d, followKey(f.Token))
	f.shows, f.at, f.restored = nil, 0, false
}

func (c *Center) say(d *device, f *followed, shows *push.Event) {
	halt(&f.again)
	c.send(&job{to: d, subject: f.tag(), kind: follow, action: change, follow: f.Follow, event: *shows})
	f.shows, f.at, f.restored = shows, now(), false
}

// tag is what the card's tag is made of.
func (f *followed) tag() string { return "follow:" + f.Subject.Name() }

func (c *Center) showIn(d *device, f *followed, wait time.Duration) {
	c.after(&f.again, wait, func() {
		if set := c.set(d); set != nil && f.token(set) {
			c.show(d, f)
		}
	})
}

// token tells whether the device still has this card.
func (f *followed) token(set *push.Device) bool {
	return set.Target != nil && slices.Contains(set.Target.Cards.Follows, f.Follow)
}

// note keeps with the device that a card was seen at work, or when it goes away, for the next start.
func (c *Center) note(d *device, f *followed, end *push.End) {
	if set := c.set(d); set != nil && f.token(set) {
		c.keep(d, set.Noting(f.Follow, end))
	}
}

// over takes away a card whose time is over, unless its work went on just before.
func (c *Center) over(d *device, f *followed) {
	set := c.set(d)
	if set == nil || !f.token(set) {
		return
	}
	if a := c.doing(); a != nil {
		if shows, _ := c.look(a, f.Subject, true); atWork(shows) {
			c.show(d, f)
			return
		}
	}
	if c.Server.Foreground(d.id) {
		c.unshown(d, f)
		return
	}
	c.finish(d, f, cmp.Or(f.endPhase, push.Done))
}

// finish takes a card away. Until there is an access token for that, it is kept in mind.
func (c *Center) finish(d *device, f *followed, phase string) {
	f.halt()
	waits := c.send(&job{to: d, subject: f.tag(), kind: follow, action: end, follow: f.Follow,
		event: push.Event{Kind: push.Following, Phase: phase, Count: new(int64(0))}})
	if !waits {
		delete(d.follows, f.Token)
	}
}

// sameWork tells whether what a card says of work that goes on differs only in what may wait to be sent.
func sameWork(a, b *push.Event) bool {
	if a == nil || b.Phase != push.Working {
		return false
	}
	x, y := *a, *b
	for _, e := range []*push.Event{&x, &y} {
		e.Line, e.Since, e.Files, e.PullRequest = "", 0, 0, 0
		e.Lines = slices.Clone(e.Lines)
		for i := range e.Lines {
			line := &e.Lines[i]
			line.Title, line.Detail, line.AgentID, line.BotID = "", "", "", ""
		}
	}
	return reflect.DeepEqual(x, y)
}
