package notify

import (
	"cmp"
	"reflect"
	"regexp"
	"slices"
	"time"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/push"
)

// cardSubject is what the tag of a phone's own card is made of.
const cardSubject = "activity"

const (
	// How long a card shows that a turn failed, that one ended, and that a limit was reached.
	failedFor = 15 * time.Minute
	endedFor  = 2 * time.Minute
	limitFor  = 30 * time.Minute
	// A card whose small changes came every second would make the phone's island jump, so they wait.
	runningEvery = 20 * time.Second
	// A card that waits for background tasks is sent again before it counts as out of date.
	backgroundEvery = 20 * time.Minute
	// endingFor is how long a card can be there that the phone did not give a token for.
	endingFor = 8 * time.Hour
)

// card is a phone's own card, as far as this host knows.
type card struct {
	running bool
	// shows is what was sent last, nil for what has to be sent again, and at when.
	shows *push.Event
	at    int64
	token string
	// A card that was started awaits its token, without which it cannot be changed or ended.
	awaits bool
	start  *job
	// ending is since when it should be gone, or 0.
	ending int64
}

// Activity takes the list of what goes on at this host. It is kept as it is until a card needs it, and
// may not be written to again.
func (c *Center) Activity(list js.Value) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.news = list
	c.changed()
}

// doing is what goes on, or nil while that is not known.
func (c *Center) doing() *activity {
	if c.news != nil {
		if a := readActivity(c.news); a != nil {
			c.activity = a
		}
		c.news = nil
	}
	return c.activity
}

// changed has the cards of the phones catch up in a moment, so that a burst of changes is one.
func (c *Center) changed() {
	c.all() // So that all are known.
	for _, d := range c.devices {
		set := c.set(d)
		if (set == nil || set.Target == nil) && d.card == nil && len(d.follows) == 0 {
			continue
		}
		halt(&d.again)
		if d.settle != nil {
			continue
		}
		c.after(&d.settle, settleFor, func() {
			c.update(d)
			c.follow(d)
			c.expire()
		})
	}
}

// expire has the cards change when the first thing that they show for a while is over.
func (c *Center) expire() {
	a := c.doing()
	if a == nil {
		return
	}
	first, now := int64(0), now()
	until := func(at int64, shown time.Duration) {
		if at += shown.Milliseconds(); at > now && (first == 0 || at < first) {
			first = at
		}
	}
	for _, r := range a.failed {
		until(r.at, failedFor)
	}
	for _, r := range slices.Concat(a.ended, a.background) {
		until(r.at, endedFor)
	}
	if l := a.limit; l != nil && l.paused > 0 {
		at := l.resetsAt
		if over := l.pausedAt + limitFor.Milliseconds(); l.pausedAt != 0 && (at == 0 || over < at) {
			at = over
		}
		until(at, 0)
	}
	if first == 0 {
		halt(&c.expiry)
		return
	}
	c.after(&c.expiry, time.Duration(first-now)*time.Millisecond, c.changed)
}

var (
	asksToRun  = regexp.MustCompile(`(?i)^(?:Wants to run|Run)\b`)
	asksToEdit = regexp.MustCompile(`(?i)^(?:Wants to (?:edit|delete|move)|Edit)\b`)
)

// pick is what the card of a phone shows now, or nil when nothing: first what waits for the user, then
// what failed, runs or just ended, a limit, and last what still runs in the background.
func (c *Center) pick(d *device, set *push.Device) *push.Event {
	focused := c.Server.Focused(d.id)
	heard := func(session string) bool { return !slices.Contains(set.Choices.Muted, session) }
	if set.Choices.Permission {
		if event := c.pickWaiting(focused, heard); event != nil {
			return event
		}
	}
	a := c.doing()
	if a == nil || !set.Knows(push.Rich) {
		return nil
	}
	now := now()
	// The one of the sessions that the device showed last, or else the first.
	best := func(list []recent) *recent {
		if i := slices.IndexFunc(list, func(r recent) bool { return slices.Contains(focused, r.session) }); i >= 0 {
			return &list[i]
		}
		if len(list) > 0 {
			return &list[0]
		}
		return nil
	}
	if set.Choices.Errors {
		if r := best(only(a.failed, func(r recent) bool { return heard(r.session) && now-r.at < failedFor.Milliseconds() })); r != nil {
			return &push.Event{Kind: push.Failed, SessionID: r.session, AgentID: r.agent, Title: r.title, Body: r.body, ExitCode: r.exitCode, Project: r.project}
		}
	}
	if !set.Shows(push.Rich) {
		return nil
	}
	tellsBackground := set.Shows(push.Background)
	runs := only(a.running, func(r running) bool { return heard(r.session) && !(tellsBackground && r.waitsOnBackground) })
	if len(runs) > 0 {
		return c.pickRunning(runs, focused, set.Shows(push.Rows) && len(set.Target.Cards.Follows) == 0)
	}
	var left []recent
	if tellsBackground {
		left = only(a.background, func(r recent) bool { return heard(r.session) && (r.open || set.Choices.TurnEnded) })
	}
	if set.Choices.TurnEnded {
		type one struct {
			recent
			left bool
		}
		var all []one
		for _, r := range a.ended {
			all = append(all, one{r, false})
		}
		for _, r := range left {
			if !r.open {
				all = append(all, one{r, true})
			}
		}
		all = only(all, func(r one) bool { return heard(r.session) && now-r.at < endedFor.Milliseconds() })
		slices.SortStableFunc(all, func(a, b one) int { return cmp.Compare(b.at, a.at) })
		if i := max(0, slices.IndexFunc(all, func(r one) bool { return slices.Contains(focused, r.session) })); i < len(all) {
			return all[i].event(all[i].left)
		}
	}
	if l := a.limit; l != nil && l.paused > 0 && (set.Choices.Limits == nil || *set.Choices.Limits) &&
		(l.resetsAt == 0 || l.resetsAt > now) && (l.pausedAt == 0 || now-l.pausedAt < limitFor.Milliseconds()) {
		return &push.Event{Kind: push.Limit, AgentID: l.agent, Label: l.label, PlanLabel: l.plan, ResetsAt: l.resetsAt, PausedSessions: l.paused, PausedAt: l.pausedAt}
	}
	if r := best(left); r != nil {
		return r.event(true)
	}
	return nil
}

func only[T any](list []T, which func(T) bool) (some []T) {
	for _, item := range list {
		if which(item) {
			some = append(some, item)
		}
	}
	return some
}

// event shows a turn that ended, and with left, that what it left in the background still runs.
func (r *recent) event(left bool) *push.Event {
	e := &push.Event{Kind: push.TurnEnded, SessionID: r.session, AgentID: r.agent, Title: r.title, Body: r.body,
		WorkedMs: r.workedMs, ChangedFiles: r.changedFiles, Project: r.project}
	if left {
		e.WaitsOnBackground, e.BackgroundTasks = true, r.left
	}
	return e
}

func (c *Center) pickWaiting(focused []string, heard func(string) bool) *push.Event {
	count := int64(0)
	waits := func(session string) bool { return heard(session) && c.waitingIn(session) != nil }
	session := ""
	for _, w := range c.waiting {
		if heard(w.session) {
			count += int64(len(w.requests))
			session = cmp.Or(session, w.session)
		}
	}
	if count == 0 {
		return nil
	}
	for _, asked := range c.asked {
		if heard(asked) {
			session = asked
		}
	}
	if i := slices.IndexFunc(focused, waits); i >= 0 {
		session = focused[i]
	}
	e := &push.Event{Kind: push.Waiting, Count: &count, SessionID: session}
	if a := c.asks(session); a != nil {
		told := a.told
		e.Title, e.Body, e.AgentID, e.RequestID, e.Actions, e.ActionKind, e.Quick, e.Parts =
			told.Title, told.Body, told.AgentID, told.RequestID, told.Actions, told.ActionKind, told.Quick, told.Parts
		e.DiffAdded, e.DiffRemoved = a.diffAdded, a.diffRemoved
		if e.ActionKind == "" {
			switch {
			case asksToRun.MatchString(e.Body):
				e.ActionKind = "execute"
			case asksToEdit.MatchString(e.Body):
				e.ActionKind = "edit"
			default:
				e.ActionKind = "review"
			}
		}
	}
	if a := c.doing(); a != nil {
		if since, ok := a.waiting[session]; ok {
			e.Title, e.AgentID, e.Since = cmp.Or(e.Title, since.title), since.agent, since.since
		}
	}
	return e
}

func (c *Center) pickRunning(runs []running, focused []string, rows bool) *push.Event {
	top := &runs[0]
	for _, which := range []func(running) bool{
		func(r running) bool { return slices.Contains(focused, r.session) },
		func(r running) bool { return slices.Contains(focused, r.parent) },
		func(r running) bool { return r.parent == "" },
	} {
		if i := slices.IndexFunc(runs, which); i >= 0 {
			top = &runs[i]
			break
		}
	}
	e := &push.Event{Kind: push.Running, SessionID: top.session, AgentID: top.agent, Title: top.title, Body: top.body, TurnStartedAt: top.since,
		RunningCount: len(runs), Phase: top.phase, ActivityKind: top.activity, Plan: top.plan, Project: top.project}
	if rows && len(runs) > 1 {
		e.Rows, e.RowCount = c.doing().following().rows(runs, focused)
	}
	return e
}

// rows list what runs by bot and project: first what the device showed last, then where most runs.
func (f *following) rows(runs []running, focused []string) (rows []push.Row, count int) {
	type group struct {
		push.Row
		since   int64
		focused bool
	}
	var groups []*group
	for _, r := range runs {
		of := f.about(r.session)
		row := push.Row{Kind: "session", ID: r.session, Name: r.title}
		switch project := cmp.Or(of.project, r.project); {
		case of.bot != "":
			row = push.Row{Kind: "bot", ID: of.bot, Name: cmp.Or(of.botName, f.bots[of.bot].name, r.title)}
		case !of.scratch && !of.botMain && project != "":
			row = push.Row{Kind: "project", ID: project, Name: cmp.Or(f.projects[of.project], r.project, project)}
		}
		i := slices.IndexFunc(groups, func(g *group) bool { return g.Kind == row.Kind && g.ID == row.ID })
		if i < 0 {
			i = len(groups)
			groups = append(groups, &group{Row: row, since: r.since})
		}
		g := groups[i]
		g.Count++
		if r.since >= g.since {
			g.since, g.AgentID = r.since, r.agent
		}
		g.focused = g.focused || slices.Contains(focused, r.session) || r.parent != "" && slices.Contains(focused, r.parent)
	}
	slices.SortFunc(groups, func(a, b *group) int {
		if a.focused != b.focused {
			if a.focused {
				return -1
			}
			return 1
		}
		return cmp.Or(cmp.Compare(b.Count, a.Count), cmp.Compare(b.since, a.since), cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.ID, b.ID))
	})
	for _, g := range groups[:min(len(groups), push.MaxRows)] {
		rows = append(rows, g.Row)
	}
	return rows, len(groups)
}

// sameButDetails tells whether what runs differs only in what may wait to be sent.
func sameButDetails(a, b *push.Event) bool {
	if a == nil || b == nil || b.Kind != push.Running {
		return false
	}
	x, y := *a, *b
	for _, e := range []*push.Event{&x, &y} {
		e.Body, e.Phase, e.ActivityKind, e.TurnStartedAt = "", "", "", 0
	}
	return reflect.DeepEqual(x, y)
}

// update brings a phone's own card up to what goes on.
func (c *Center) update(d *device) {
	halt(&d.again)
	now, set, was := now(), c.set(d), d.card
	if was != nil && was.ending != 0 && now-was.ending > endingFor.Milliseconds() {
		d.card, was = nil, nil
	}
	if was == nil {
		was = &card{}
	}
	var cards push.Cards
	var shows *push.Event
	if set != nil && set.Target != nil {
		cards = set.Target.Cards
		// A card that is there stays so while the user is at the desktop app, but none is started.
		if cards.Update != "" || cards.Start != "" && !c.held(set.Choices) {
			shows = c.pick(d, set)
		}
	}
	ending := func() int64 { return cmp.Or(was.ending, now) }

	if c.Server.Foreground(d.id) {
		// The app in front changes its card itself. What it shows once it is away is not known here.
		if was.awaits && cards.Update == "" {
			d.card = &card{running: shows != nil, awaits: true, start: was.start}
			if shows == nil {
				d.card.ending = ending()
			}
			c.cancel(d, cardKey)
		} else if d.card != nil {
			d.card = nil
			c.cancel(d, cardKey)
		}
		return
	}

	there := was.running || was.awaits || cards.Update != ""
	switch {
	case shows != nil && !there:
		// The app is not woken by a card that is started, so its token may come late. Only what waits for
		// the user is worth one that may have to stay for a while.
		if cards.Start == "" || shows.Kind != push.Waiting {
			return
		}
		j := &job{to: d, subject: cardSubject, kind: cardUpdate, action: start, event: *shows}
		d.card = &card{running: true, shows: shows, at: now, awaits: true, start: j}
		c.send(j)
	case shows != nil && cards.Update == "":
		d.card = &card{running: true, shows: was.shows, at: was.at, awaits: true, start: was.start}
	case shows != nil:
		c.showCard(d, cards.Update, shows)
	case !there:
	case cards.Update != "":
		c.send(&job{to: d, subject: cardSubject, kind: cardUpdate, action: end, event: push.Event{Kind: push.Waiting, Count: new(int64(0))}})
		d.card = nil
	default:
		// The phone did not say yet how to reach the card. It is ended once it does, and an app that is
		// woken can take it away before.
		d.card = &card{shows: was.shows, awaits: true, start: was.start, ending: ending()}
		c.cancel(d, cardKey)
		if was.ending == 0 && set != nil && set.Target != nil {
			c.send(&job{to: d, subject: cardSubject, kind: withdrawal, event: push.Event{Kind: push.Withdraw}})
		}
	}
}

// showCard has the card of this token show something else, if it does not already.
func (c *Center) showCard(d *device, token string, shows *push.Event) {
	c.cancel(d, endKey(token))
	now, was := now(), d.card
	if was == nil {
		was = &card{}
	}
	refresh := func() time.Duration {
		if !shows.WaitsOnBackground {
			return 1 // Never due.
		}
		return backgroundEvery - time.Duration(now-cmp.Or(was.at, now))*time.Millisecond
	}()
	if was.running && was.ending == 0 && (was.awaits || was.token == token) && refresh > 0 && reflect.DeepEqual(was.shows, shows) {
		if shows.WaitsOnBackground {
			c.updateIn(d, refresh)
		}
		if was.awaits {
			d.card = &card{running: true, shows: shows, at: cmp.Or(was.at, now), token: token}
		}
		return
	}
	if was.running && was.ending == 0 && !was.awaits && was.token == token && sameButDetails(was.shows, shows) {
		if wait := runningEvery - time.Duration(now-was.at)*time.Millisecond; wait > 0 {
			c.updateIn(d, wait)
			return
		}
	}
	c.send(&job{to: d, subject: cardSubject, kind: cardUpdate, action: change, event: *shows})
	d.card = &card{running: true, shows: shows, at: now, token: token}
	if shows.WaitsOnBackground {
		c.updateIn(d, backgroundEvery)
	}
}

func (c *Center) updateIn(d *device, wait time.Duration) {
	c.after(&d.again, wait, func() { c.update(d) })
}

// notStarted says that a card was surely not started, so that no token is waited for.
func (c *Center) notStarted(j *job) {
	if d := j.to; j.kind == cardUpdate && j.action == start && d.card != nil && d.card.awaits && d.card.start == j {
		d.card = nil
	}
}

// cardApplies tells whether a change of a phone's own card still fits what goes on.
func (c *Center) cardApplies(j *job, set *push.Device) bool {
	if set.Target == nil || c.Server.Foreground(j.to.id) ||
		c.held(set.Choices) && (j.action == start || set.Target.Cards.Update == "") || !fitsCards(j, set) {
		return false
	}
	shows := c.pick(j.to, set)
	return shows != nil && (shows.Kind == push.Waiting || j.action != start && j.event.Kind != push.Waiting)
}

// fitsCards tells whether the phone's cards know what one is to show.
func fitsCards(j *job, set *push.Device) bool {
	switch {
	case j.kind != cardUpdate || j.action == end || j.event.Kind == push.Waiting:
		return true
	case j.event.Kind == push.Failed:
		// A phone that only wants to hear what needs its user also hears this.
		return set.Knows(push.Rich)
	case j.event.WaitsOnBackground:
		return set.Shows(push.Background)
	}
	return set.Shows(push.Rich)
}

// staleAfter is when a card says that it may be out of date, 0 for never.
func (j *job) staleAfter(at int64) time.Duration {
	if j.action == end {
		return 0
	}
	e := &j.event
	switch {
	case e.Kind == push.Following:
		if e.Phase == push.Working || e.Phase == push.NeedsYou || e.Phase == push.InBackground {
			return 30 * time.Minute
		}
		return 0
	case e.Kind == push.TurnEnded && !e.WaitsOnBackground:
		return endedFor
	case e.Kind == push.Failed:
		return failedFor
	case e.Kind == push.Waiting && j.action == start:
		return 10 * time.Minute
	case e.Kind == push.Limit:
		// In whole seconds, and no less than the gateway takes.
		until := func(moment int64) time.Duration {
			return max(time.Minute, time.Duration(min(limitFor.Milliseconds(), moment-at)+999)/1000*time.Second)
		}
		left := limitFor
		if e.PausedAt != 0 {
			left = until(e.PausedAt + limitFor.Milliseconds())
		}
		if e.ResetsAt != 0 {
			left = min(left, until(e.ResetsAt))
		}
		return min(left, limitFor)
	}
	return 30 * time.Minute
}
