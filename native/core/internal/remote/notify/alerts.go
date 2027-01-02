package notify

import (
	"cmp"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/devices"
	"github.com/kettuai/kettu/native/core/internal/remote/push"
)

// mostWithdrawn is how many notifications a browser is told to take away at once.
const mostWithdrawn = 200

// Attention takes what the agent host says needs the user. ok is false for a message that is none.
func (c *Center) Attention(message js.Value) (ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	a := c.readAttention(message)
	if a == nil {
		return false
	}
	// A turn that ended in front of someone was seen there.
	if a.told.Kind == push.TurnEnded && !a.reminder && c.seenInFront(a) {
		return true
	}
	a.at = now()
	c.dropLate()
	if a.session != "" {
		c.open[a.subject] = a
	}
	waits := a.told.Kind == push.Permission
	if waits {
		if a.request != "" {
			c.requests[a.subject] = append(slices.DeleteFunc(c.requests[a.subject], func(other *attention) bool {
				return other.request == a.request
			}), a)
		}
		c.asked = append(slices.DeleteFunc(c.asked, func(session string) bool { return session == a.subject }), a.subject)
	}
	for _, d := range c.all() {
		c.consider(d, a)
	}
	if waits {
		c.changed()
	}
	return true
}

// seenInFront tells whether someone had the session in front. The agent host also lists a device whose
// app is in the background, which did not.
func (c *Center) seenInFront(a *attention) bool {
	if a.local != nil && *a.local || a.local == nil && a.front && len(a.devices) == 0 {
		return true
	}
	return slices.ContainsFunc(a.devices, c.Server.Foreground) ||
		slices.ContainsFunc(c.all(), func(d *device) bool { return c.Server.Showing(d.id, a.session) })
}

func (c *Center) dropLate() {
	before := now() - late.Milliseconds()
	maps.DeleteFunc(c.open, func(_ string, a *attention) bool {
		return a.told.Kind != push.Permission && !a.reminder && a.at < before
	})
}

func wants(choices push.Choices, a *attention) bool {
	switch {
	case a.reminder || a.told.Kind == push.Permission:
		return choices.Permission
	case a.told.Kind == push.TurnEnded:
		return choices.TurnEnded
	case a.told.Kind == push.Failed:
		return choices.Errors
	case a.told.Kind == push.PlanLimit:
		return choices.Limits != nil && *choices.Limits
	}
	return choices.Routines
}

// consider has a device told of something in a moment, if it wants to hear it now.
func (c *Center) consider(d *device, a *attention) {
	set := c.set(d)
	if !set.Reachable() || !wants(set.Choices, a) || c.held(set.Choices) || c.showsItself(d, set) {
		return
	}
	if a.session != "" && (slices.Contains(set.Choices.Muted, a.session) || c.Server.Showing(d.id, a.session) ||
		slices.Contains(a.devices, d.id) && c.Server.Foreground(d.id)) {
		return
	}
	d.drop(a.subject)
	m := &merging{of: a}
	d.merging[a.subject] = m
	c.after(&m.timer, mergeFor, func() {
		delete(d.merging, a.subject)
		c.tell(d, a)
	})
}

// drop has a notification not go out that is about to.
func (d *device) drop(subject string) {
	if m := d.merging[subject]; m != nil {
		halt(&m.timer)
		delete(d.merging, subject)
	}
}

func (c *Center) tell(d *device, a *attention) {
	set := c.set(d)
	if set == nil || !set.Reachable() || c.held(set.Choices) || c.showsItself(d, set) ||
		a.session != "" && c.Server.Showing(d.id, a.session) || !c.applies(a) {
		return
	}
	d.told[a.subject] = told{a.told.Kind, a.request}
	c.send(&job{to: d, subject: a.subject, kind: alert, event: a.told, at: a.at})
}

// applies tells whether something still needs the user: its request waits, or its turn was not seen.
func (c *Center) applies(a *attention) bool {
	switch {
	case a.session == "":
		return true
	case a.told.Kind == push.Permission:
		return c.waits(a)
	}
	return c.open[a.subject] == a
}

// waitingIn lists the requests that wait in a session.
func (c *Center) waitingIn(session string) []string {
	if i := slices.IndexFunc(c.waiting, func(w waits) bool { return w.session == session }); i >= 0 {
		return c.waiting[i].requests
	}
	return nil
}

func (c *Center) waits(a *attention) bool {
	requests := c.waitingIn(a.session)
	// A routine's request is not named: it is enough that its session waits.
	return requests != nil && (a.request == "" || slices.Contains(requests, a.request))
}

// asks is the latest request of a session that still waits, or what else is open in it, or nil.
func (c *Center) asks(session string) *attention {
	if a := c.lastRequest(session); a != nil {
		return a
	}
	return c.open[session]
}

func (c *Center) lastRequest(session string) *attention {
	for _, a := range slices.Backward(c.requests[session]) {
		if c.waits(a) {
			return a
		}
	}
	return nil
}

// Waiting takes what waits for an answer now, by session. What is not in it was answered or taken back.
func (c *Center) Waiting(message js.Value) {
	waiting, ok := readWaiting(message)
	if !ok {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.waiting = waiting
	answered := func(a *attention) bool { return a.told.Kind == push.Permission && !c.waits(a) }
	c.asked = slices.DeleteFunc(c.asked, func(session string) bool { return c.waitingIn(session) == nil })
	for session, requests := range c.requests {
		if c.requests[session] = slices.DeleteFunc(requests, answered); len(c.requests[session]) == 0 {
			delete(c.requests, session)
		}
	}
	for subject, a := range c.open {
		if !answered(a) {
			continue
		}
		if other := c.lastRequest(subject); other != nil {
			c.open[subject] = other
		} else {
			delete(c.open, subject)
		}
	}
	for _, d := range c.devices {
		for subject, m := range d.merging {
			if answered(m.of) {
				d.drop(subject)
			}
		}
		for subject, what := range d.told {
			// While another request of the session waits, the notification stays: who answers it finds out.
			if what.kind == push.Permission && c.waitingIn(subject) == nil {
				c.withdraw(d, subject)
			}
		}
	}
	c.changed()
}

// Seen says that someone looked at a session, which is then told of no more.
func (c *Center) Seen(session string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, subject := range []string{session, reminderOf(session)} {
		if a := c.open[subject]; a != nil && a.told.Kind != push.Permission {
			delete(c.open, subject)
		}
		for _, d := range c.devices {
			if m := d.merging[subject]; m != nil && m.of.told.Kind != push.Permission {
				d.drop(subject)
			}
			if what, ok := d.told[subject]; ok && what.kind != push.Permission {
				c.withdraw(d, subject)
			}
		}
	}
}

// Present says whether the user is at the desktop app. Once they leave, the devices that were left alone
// hear of the requests that wait and of what ended just before.
func (c *Center) Present(at bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	before := c.user
	if at {
		if c.user = present; before != present {
			c.changed()
		}
		return
	}
	if c.user = absent; before != present {
		return
	}
	c.dropLate()
	byAge := slices.SortedFunc(maps.Values(c.open), func(a, b *attention) int { return cmp.Compare(a.at, b.at) })
	for _, a := range byAge {
		if a.told.Kind == push.Permission {
			if !c.waits(a) {
				delete(c.open, a.subject)
				continue
			}
		} else if !a.reminder && now()-a.at > catchUp.Milliseconds() {
			continue
		}
		for _, d := range c.all() {
			if what, ok := d.told[a.subject]; !ok || what != (told{a.told.Kind, a.request}) {
				c.consider(d, a)
			}
		}
	}
	c.changed()
}

// withdraw takes a notification back.
func (c *Center) withdraw(d *device, subject string) {
	delete(d.told, subject)
	event := push.Event{Kind: push.Withdraw}
	if !strings.HasPrefix(subject, "routines:") {
		event.SessionID = strings.TrimPrefix(subject, reminderOf(""))
	}
	c.send(&job{to: d, subject: subject, kind: withdrawal, event: event})
}

// DeviceAsks says that a device of the account asks to be added. The others are told once, however often
// the request changes.
func (c *Center) DeviceAsks(request int64, name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.request == request {
		return
	}
	c.request = request
	c.notice("", job{subject: deviceAsks, event: push.Event{
		Title: c.Texts.Say("push.deviceRequestTitle", "device", name, "host", c.HostName()),
		Body:  c.Texts.Say("push.deviceRequestBody"),
		Kind:  push.DeviceRequest, RequestID: request,
	}})
}

// DeviceAnswered says that such a request was answered, or is over.
func (c *Center) DeviceAnswered(request int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.request != request {
		return
	}
	c.request = -1
	for _, d := range c.devices {
		if d.asked {
			d.asked = false
			c.send(&job{to: d, subject: deviceAsks, kind: withdrawal, event: push.Event{Kind: push.Withdraw}})
		}
	}
}

// DeviceJoined tells all other devices of a new one.
func (c *Center) DeviceJoined(joined devices.Device) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.notice(joined.ID, job{subject: "device-joined:" + joined.ID, event: push.Event{
		Title: c.Texts.Say("push.deviceJoinedTitle", "device", joined.Name, "host", c.HostName()),
		Body:  c.Texts.Say("push.deviceJoinedBody"),
		Kind:  push.DeviceJoined, DeviceID: joined.ID,
	}})
}

// notice tells all devices but one at once. One in front shows such a thing in the app.
func (c *Center) notice(except string, notice job) {
	for _, d := range c.all() {
		set := c.set(d)
		if d.id == except || !set.Reachable() || !set.Choices.Device || c.held(set.Choices) || c.Server.Foreground(d.id) {
			continue
		}
		// Only a request is taken back later. That a device joined stays true.
		d.asked = d.asked || notice.subject == deviceAsks
		j := notice
		j.to, j.kind, j.at = d, alert, now()
		c.send(&j)
	}
}

// valid tells whether what is about to be sent still applies.
func (c *Center) valid(j *job) bool {
	set := c.set(j.to)
	if set == nil || !set.Reachable() {
		return false
	}
	switch {
	case j.kind == follow:
		return set.Target != nil && (j.action == end || !c.Server.Foreground(j.to.id) && slices.Contains(set.Target.Cards.Follows, j.follow))
	case j.kind == withdrawal || j.action == end:
		return true
	case j.kind == cardUpdate:
		return c.cardApplies(j, set)
	}
	if c.held(set.Choices) {
		return false
	}
	switch j.event.Kind {
	case push.Permission:
		requests := c.waitingIn(j.event.SessionID)
		request, named := j.event.RequestID.(string)
		return requests != nil && (!named || slices.Contains(requests, request))
	case push.TurnEnded, push.RoutineEnded:
		return c.open[j.subject] != nil && (j.reminds() || now()-j.at <= late.Milliseconds())
	case push.Failed:
		return c.open[j.subject] != nil
	}
	return true
}

func (j *job) reminds() bool { return strings.HasPrefix(j.subject, reminderOf("")) }

// keepFor is how long Apple keeps a notification for a phone that is offline. What waits for the user
// stays longer.
func (j *job) keepFor() time.Duration {
	switch j.event.Kind {
	case push.TurnEnded, push.RoutineEnded, push.DeviceJoined:
		if !j.reminds() {
			return 10 * time.Minute
		}
	}
	return time.Hour
}
