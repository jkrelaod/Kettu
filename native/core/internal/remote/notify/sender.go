package notify

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/push"
	"github.com/kettuai/kettu/native/core/internal/remote/reach"
)

const (
	// A push that fails is tried again after a wait that doubles each time.
	mostTries = 6
	firstWait = time.Second
	mostWait  = time.Minute
	answerFor = 15 * time.Second
	// freshFor is how long a change of a card is worth sending: a late one could take the place of a
	// newer one.
	freshFor = 45 * time.Second
	// The end of a card waits for an access token for as long as a card can be there.
	endsFor  = endingFor
	mostEnds = 64
	slow     = 2 * time.Second
)

// kind is what a job does.
type kind int

const (
	alert      kind = iota // A notification.
	withdrawal             // That it no longer applies.
	cardUpdate             // The phone's own card.
	follow                 // One that follows something.
)

// What is done to a card, in the gateway's words.
const (
	start  = "start"
	change = "update"
	end    = "end"
)

// job is something that a device is told.
type job struct {
	to      *device
	subject string
	kind    kind
	action  string
	event   push.Event
	// at is when what an alert tells of happened.
	at     int64
	follow push.Follow
}

// entry is a job on its way.
type entry struct {
	*job
	// A newer push takes the place of one with the same key.
	key                string
	token, environment string
	// since is when it was last added to its lane, or began to wait for an access token.
	since  int64
	tries  int
	ctx    context.Context
	cancel context.CancelFunc
	// delivered says that it was taken, and uncertain that it may have been.
	delivered, uncertain bool
	// spent is for the end of a card whose token the device has no more.
	spent bool
}

// lane sends to one device, one after the other, so that no withdrawal overtakes what it takes back.
type lane struct {
	queue   []*entry
	active  *entry
	running bool
}

const cardKey = "card"

func followKey(token string) string { return "follow:" + token }
func endKey(token string) string    { return "end:" + token }
func tagKey(subject string) string  { return "tag:" + subject }

// key is that of the job when it goes to this token.
func (j *job) key(token string) string {
	switch {
	case j.action == end:
		return endKey(token)
	case j.kind == cardUpdate:
		return cardKey
	case j.kind == follow:
		return followKey(token)
	}
	return tagKey(j.subject)
}

// token is the one a job goes to, "" while the phone has none for it.
func (j *job) token(set *push.Device) string {
	switch target := set.Target; {
	case target == nil:
		return ""
	case j.kind == cardUpdate && j.action == start:
		return target.Cards.Start
	case j.kind == cardUpdate:
		return target.Cards.Update
	case j.kind != follow:
		return target.APNs.Token
	case slices.Contains(target.Cards.Follows, j.follow):
		return j.follow.Token
	}
	return ""
}

// send has a device told. waits is for the end of a card that cannot go out before there is an access
// token.
func (c *Center) send(j *job) (waits bool) {
	set := c.set(j.to)
	if set == nil || c.stopped {
		return false
	}
	if set.Web != nil && (j.kind == alert || j.kind == withdrawal) && j.subject != deviceAsks {
		c.sendWeb(j, set)
	}
	token := j.token(set)
	if token == "" || !fitsCards(j, set) {
		c.notStarted(j)
		return false
	}
	e := &entry{job: j, key: j.key(token), token: token, environment: set.Target.APNs.Environment}
	if j.action == change {
		c.dropEnd(j.to, endKey(token)) // The card goes on.
	}
	if c.access != "" {
		c.sendEnds()
		c.enqueue(e)
	} else {
		if !c.silent {
			c.Log("info", "Not signed in to a Kettu account, so devices get no notifications")
			c.silent = true
		}
		c.notStarted(j)
		if c.signedOut {
			c.dropEnds()
		} else if j.action == end {
			c.cancelChanges(e)
			if !j.to.phone.has(e.key) {
				return c.wait(e)
			}
		}
	}
	if j.action == end {
		c.forgetToken(j, token) // It is good for nothing else now.
	}
	return false
}

// cancelChanges has the changes of a card not go out that is ended.
func (c *Center) cancelChanges(e *entry) {
	if e.kind == cardUpdate {
		c.cancel(e.to, cardKey)
	} else {
		c.cancel(e.to, followKey(e.token))
	}
}

func (c *Center) enqueue(e *entry) {
	if e.action == end {
		// It goes before the changes of its card, but one end is enough.
		c.cancelChanges(e)
		if e.to.phone.has(e.key) {
			return
		}
	} else {
		c.cancel(e.to, e.key)
	}
	c.add(&e.to.phone, e, c.toPhone)
}

func (c *Center) add(l *lane, e *entry, try func(*entry) *failure) {
	e.since = now()
	e.ctx, e.cancel = context.WithCancel(context.Background())
	l.queue = append(l.queue, e)
	if !l.running {
		l.running = true
		go c.run(l, try)
	}
}

// has tells whether a push with this key is on its way.
func (l *lane) has(key string) bool {
	on := func(e *entry) bool { return e.key == key && e.ctx.Err() == nil }
	return l.active != nil && on(l.active) || slices.ContainsFunc(l.queue, on)
}

// drop cancels what is on its way with this key, and gives what was not begun.
func (l *lane) drop(key string) (waited []*entry) {
	l.queue = slices.DeleteFunc(l.queue, func(e *entry) bool {
		if e.key == key {
			e.cancel()
			waited = append(waited, e)
		}
		return e.key == key
	})
	if l.active != nil && l.active.key == key {
		l.active.cancel()
	}
	return waited
}

func (c *Center) cancel(d *device, key string) {
	c.dropEnd(d, key)
	for _, e := range d.phone.drop(key) {
		c.notStarted(e.job)
	}
}

// run sends what is in a lane until there is nothing left.
func (c *Center) run(l *lane, try func(*entry) *failure) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for len(l.queue) > 0 {
		e := l.queue[0]
		l.queue, l.active = l.queue[1:], e
		c.deliver(e, try)
		e.cancel()
		l.active = nil
		if !e.delivered && !e.uncertain {
			c.notStarted(e.job)
		}
	}
	l.running = false
}

// failure is why a push was not taken that is tried again, after a wait if one was asked for.
type failure struct {
	reason string
	after  time.Duration
}

func (c *Center) deliver(e *entry, try func(*entry) *failure) {
	// A card that follows something keeps how that ended, even when it says so late.
	passing := e.kind == cardUpdate && e.action != end || e.kind == follow && e.action == change && e.event.Phase == push.Working
	for e.tries = 1; ; e.tries++ {
		if e.ctx.Err() != nil || passing && now()-e.since > freshFor.Milliseconds() || !c.valid(e.job) {
			return
		}
		failed := try(e)
		if failed == nil {
			return
		}
		if e.tries == mostTries {
			c.Log("warn", fmt.Sprintf("Gave up a notification for device %s after %d tries: %s", e.to.id, e.tries, failed.reason))
			return
		}
		wait := time.NewTimer(min(mostWait, cmp.Or(failed.after, firstWait<<(e.tries-1))))
		c.mu.Unlock()
		select {
		case <-wait.C:
		case <-e.ctx.Done():
			wait.Stop()
		}
		c.mu.Lock()
	}
}

// ask sends a request for an entry, and leaves the center to others meanwhile. Without an answer and a
// failure, there is nothing left to do.
func (c *Center) ask(e *entry, what, url, body string, headers []string) (*reach.Answer, *failure) {
	sent := now()
	e.uncertain = true
	c.mu.Unlock()
	ctx, cancel := context.WithTimeout(e.ctx, answerFor)
	answer, err := c.Net.Ask(ctx, "POST", url, "", body, headers...)
	cancel()
	c.mu.Lock()
	if err != nil {
		switch {
		case e.ctx.Err() != nil:
			return nil, nil
		case errors.Is(err, context.DeadlineExceeded):
			return nil, &failure{reason: "no answer"}
		}
		return nil, &failure{reason: "unreachable"}
	}
	e.uncertain = false
	if answer.Status/100 != 2 {
		return answer, nil
	}
	e.delivered = true
	took := struct {
		Device  string `json:"device"`
		Kind    string `json:"kind"`
		Ms      int64  `json:"ms"`
		Gateway int64  `json:"gatewayMs"`
		Tries   int    `json:"attempts"`
	}{e.to.id, what, now() - e.since, now() - sent, e.tries}
	level := "debug"
	if e.kind == alert || e.tries > 1 || took.Ms >= slow.Milliseconds() {
		level = "info"
	}
	c.Delivered(level, "push accepted", took)
	return nil, nil
}

// refused is for a status other than one that took the push.
func (c *Center) refused(e *entry, by string, answer *reach.Answer, reason string) *failure {
	if answer.Status == http.StatusTooManyRequests || answer.Status >= 500 {
		failed := &failure{reason: reason}
		if seconds, err := strconv.ParseFloat(answer.Header.Get("Retry-After"), 64); err == nil && seconds > 0 {
			failed.after = time.Duration(min(seconds, mostWait.Seconds()) * float64(time.Second))
		}
		return failed
	}
	c.Log("warn", fmt.Sprintf("The %s refused a notification for device %s: %s", by, e.to.id, reason))
	return nil
}

func (c *Center) host() *push.Host { return &push.Host{ID: c.ID, Name: c.HostName(), Key: c.Key} }

// toPhone tries to send to a phone once.
func (c *Center) toPhone(e *entry) *failure {
	d := e.to
	known, _ := c.Devices.Get(d.id)
	set, key := c.set(d), known.Key()
	if set == nil || key == nil || !fitsCards(e.job, set) {
		return nil
	}
	if c.access == "" {
		if e.action == end && !c.signedOut {
			e.spent = true
			c.wait(e)
		}
		return nil
	}
	host, to := c.host(), set.Reader(key)
	var p *push.Push
	switch e.kind {
	case alert:
		p = host.Alert(to, e.event, e.subject, cmp.Or(e.at, e.since), e.keepFor())
	case withdrawal:
		p = host.Withdrawal(to, e.event, e.subject, e.since)
	default:
		p = host.Card(to, e.event, e.subject, e.action, e.since, e.staleAfter(e.since))
	}
	if p == nil {
		c.Log("warn", fmt.Sprintf("A notification for device %s is too long to send", d.id))
		return nil
	}
	body, headers := host.Request(c.Gateway, c.access, e.token, e.environment, p)
	what := map[kind]string{alert: "alert", withdrawal: "background"}[e.kind]
	answer, failed := c.ask(e, cmp.Or(what, "activity"), c.Gateway+push.Path, body, headers)
	if answer == nil {
		return failed
	}
	refusal := push.Refusal(answer.Body)
	if answer.Status == http.StatusGone || refusal == push.Unregistered {
		c.Log("info", fmt.Sprintf("Apple no longer takes a push token of device %s", d.id))
		if c.forgetToken(e.job, e.token) {
			c.changed()
		}
		return nil
	}
	if refusal == push.SignedOut {
		c.dropEnds()
	}
	return c.refused(e, "push gateway", answer, cmp.Or(refusal, fmt.Sprintf("status %d", answer.Status)))
}

// forgetToken has the device not keep a token that is good for nothing any more. Without the one of the
// app, nothing reaches the phone.
func (c *Center) forgetToken(j *job, token string) bool {
	set := c.set(j.to)
	if set == nil || token == "" || j.token(set) != token {
		return false
	}
	var target *push.Target
	if j.kind == cardUpdate || j.kind == follow {
		target = set.Target.Without(token)
	}
	c.keep(j.to, set.At(target))
	return true
}

// wait keeps the end of a card until there is an access token, unless that took too long already.
func (c *Center) wait(e *entry) bool {
	e.since = cmp.Or(e.since, now())
	c.expireEnds()
	if set := c.set(e.to); set == nil || !e.spent && e.job.token(set) != e.token {
		return false
	}
	for _, other := range c.ends {
		if other.to == e.to && other.key == e.key {
			other.job, other.spent = e.job, other.spent || e.spent
			return true
		}
	}
	for len(c.ends) >= mostEnds {
		c.settle(c.ends[0])
		c.ends = c.ends[1:]
	}
	c.ends = append(c.ends, e)
	slices.SortStableFunc(c.ends, func(a, b *entry) int { return cmp.Compare(a.since, b.since) })
	c.expireEnds()
	return true
}

// settle is for an end that waited, and is now on its way or given up.
func (c *Center) settle(e *entry) {
	if e.spent {
		return
	}
	if f := e.to.follows[e.token]; f != nil && e.kind == follow {
		f.halt()
		delete(e.to.follows, e.token)
	}
	c.forgetToken(e.job, e.token)
}

// sendEnds sends the ends that waited for an access token.
func (c *Center) sendEnds() {
	c.silent = false
	c.expireEnds()
	ends := c.ends
	c.ends = nil
	halt(&c.endsLate)
	for _, e := range ends {
		if set := c.set(e.to); set != nil && (e.spent || e.job.token(set) == e.token) {
			c.enqueue(e)
			c.settle(e)
		}
	}
}

// dropEnds gives up the ends that wait, as nobody may send them any more.
func (c *Center) dropEnds() {
	ends := c.ends
	c.ends = nil
	halt(&c.endsLate)
	for _, e := range ends {
		c.settle(e)
	}
}

func (c *Center) dropEnd(d *device, key string) {
	if i := slices.IndexFunc(c.ends, func(e *entry) bool { return e.to == d && e.key == key }); i >= 0 {
		c.ends = slices.Delete(c.ends, i, i+1)
		c.expireEnds()
	}
}

// pruneEnds gives up the ends of cards that a device says are not there any more.
func (c *Center) pruneEnds(d *device, set *push.Device) {
	c.ends = slices.DeleteFunc(c.ends, func(e *entry) bool { return e.to == d && !e.spent && e.job.token(set) != e.token })
	c.expireEnds()
}

// expireEnds gives up the ends that waited for too long, and waits for the next one that will.
func (c *Center) expireEnds() {
	late := now() - endsFor.Milliseconds()
	for len(c.ends) > 0 && c.ends[0].since <= late {
		e := c.ends[0]
		c.ends = c.ends[1:]
		c.settle(e)
	}
	if len(c.ends) == 0 {
		halt(&c.endsLate)
		return
	}
	c.after(&c.endsLate, time.Duration(c.ends[0].since-late)*time.Millisecond, c.expireEnds)
}

// sendWeb tells a browser. A push cannot take a notification back, so its page does, when it is open.
func (c *Center) sendWeb(j *job, set *push.Device) {
	d := j.to
	key := j.key("")
	d.browser.drop(key)
	d.withdrawn = slices.DeleteFunc(d.withdrawn, func(w withdrawn) bool { return w.subject == j.subject })
	if j.kind == alert {
		c.add(&d.browser, &entry{job: j, key: key}, c.toBrowser)
		return
	}
	known, _ := c.Devices.Get(d.id)
	if known.Key() == nil {
		return
	}
	w := withdrawn{j.subject, push.Tag(known.Key(), c.ID, j.subject)}
	d.withdrawn = append(d.withdrawn, w)
	d.withdrawn = d.withdrawn[max(0, len(d.withdrawn)-mostWithdrawn):]
	c.Server.Say(d.id, js.Value(js.Stringify(struct {
		Type string   `json:"type"`
		Tags []string `json:"tags"`
	}{"notifications.withdrawn", []string{w.tag}})))
}

// toBrowser tries to send to a browser's push service once.
func (c *Center) toBrowser(e *entry) *failure {
	d := e.to
	known, _ := c.Devices.Get(d.id)
	set, key := c.set(d), known.Key()
	if set == nil || set.Web == nil || key == nil {
		return nil
	}
	if !c.Safe.Opens(d.id, set.Web) {
		c.Log("warn", fmt.Sprintf("The Web Push subscription of device %s does not open", d.id))
		return nil
	}
	request := c.host().Web(c.Safe, d.id, key, set.Web, e.event, e.subject, set.Choices.Details)
	if request == nil {
		c.Log("warn", fmt.Sprintf("A notification for device %s is too long to send", d.id))
		return nil
	}
	answer, failed := c.ask(e, "web-push", request.URL, request.Body, request.Headers)
	if answer == nil {
		return failed
	}
	if answer.Status == http.StatusNotFound || answer.Status == http.StatusGone {
		c.Log("info", fmt.Sprintf("The push service no longer takes device %s's subscription", d.id))
		if set := c.set(d); set != nil && set.Web != nil && set.Web.Endpoint == request.URL {
			left := *set
			left.Web = nil
			c.keep(d, &left)
			d.withdrawn = nil
			c.changed()
		}
		return nil
	}
	return c.refused(e, "push service", answer, fmt.Sprintf("status %d", answer.Status))
}
