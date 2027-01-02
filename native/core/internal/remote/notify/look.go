package notify

import (
	"cmp"
	"slices"

	"github.com/kettuai/kettu/native/core/internal/remote/push"
)

// outcome is how something ended. Of two at the same time, the one of the higher rank counts.
type outcome struct {
	at   int64
	line string
	rank int
}

func latest(all []outcome) (last outcome) {
	for _, o := range all {
		if o.at > last.at || o.at == last.at && o.rank > last.rank {
			last = o
		}
	}
	return last
}

// request is a session in which one waits.
type request struct{ session, title, body string }

// scene is what goes on in what a card follows.
type scene struct {
	*following
	c       *Center
	a       *activity
	subject push.Subject
	// tasks are those of a project, or the one that is followed, and in are their ids and sessions.
	tasks []*task
	in    map[string]bool

	// waiting are the sessions where requests wait, and waits tells of any other whether it is one.
	waiting    []request
	waits      map[string]bool
	working    []running
	background []recent
	ended      []recent
	// listed are all sessions in it of which the host says something.
	listed []*about
	// needing and busy are the tasks that need the user or run, where no session of them says so.
	needing, busy []*task
	// needs and works count what waits for the user and what runs.
	needs, works        int64
	failures, successes []outcome
}

// look tells what a card shows that follows this, nil when it is gone. at is when its work ended, 0 while
// it goes on or nothing says when. Only a card that was seen at work tells of a failure the user saw.
func (c *Center) look(a *activity, subject push.Subject, active bool) (shows *push.Event, at int64) {
	s := &scene{following: a.following(), c: c, a: a, subject: subject, in: map[string]bool{}, waits: map[string]bool{}}
	if s.gone() {
		return nil, 0
	}
	s.gather(active)
	e, count := &push.Event{Kind: push.Following}, int64(0)
	e.Count = &count
	switch {
	case s.needs > 0:
		e.Phase, count = push.NeedsYou, s.needs
	case s.works > 0:
		e.Phase, count = push.Working, s.works
	case len(s.background) > 0:
		e.Phase = push.InBackground
		for _, r := range s.background {
			count += r.left
		}
		e.Line = cmp.Or(s.background[0].body, s.background[0].title)
	default:
		end := latest(s.successes)
		e.Phase = push.Resting
		if failed := latest(s.failures); failed.at != 0 && failed.at >= end.at {
			e.Phase, end = push.WentWrong, failed
		}
		e.Line, at = end.line, end.at
	}
	switch subject.Kind {
	case "session":
		s.session(e)
	case "bot":
		s.bot(e)
	case "project":
		s.project(e)
	case "task":
		s.workflow(e)
	}
	e.Lines = e.Lines[:min(len(e.Lines), push.MaxLines)]
	return e, at
}

// covers tells whether a session belongs to what is followed. parent is the one that started it, "" where
// that is not said.
func (s *scene) covers(session, parent string) bool {
	of := s.about(session)
	switch s.subject.Kind {
	case "session":
		return session == s.subject.SessionID || cmp.Or(parent, of.parent) == s.subject.SessionID
	case "bot":
		return of.bot == s.subject.BotID || s.bots[s.subject.BotID].main == session
	case "project":
		if !of.scratch && !of.botMain && of.project == s.subject.Path {
			return true
		}
	}
	return s.in[session] || s.in[of.task]
}

// gone tells whether there is nothing left to follow. Where the host lists none of its kind, that is not
// known.
func (s *scene) gone() bool {
	switch s.subject.Kind {
	case "bot":
		_, known := s.bots[s.subject.BotID]
		return s.bots != nil && !known
	case "project":
		_, known := s.projects[s.subject.Path]
		return s.projects != nil && !known
	case "task":
		return s.listsTasks && s.task(s.subject.TaskID) == nil
	}
	session := s.subject.SessionID
	_, waits := s.a.waiting[session]
	is := func(r recent) bool { return r.session == session }
	return s.sessions != nil && !s.sessions[session] && !waits && s.c.waitingIn(session) == nil &&
		!slices.ContainsFunc(s.running, func(r running) bool { return r.session == session }) &&
		!slices.ContainsFunc(s.following.background, is) && !slices.ContainsFunc(s.a.failed, is) && !slices.ContainsFunc(s.a.ended, is)
}

func (s *scene) gather(active bool) {
	now := now()
	lately := func(at int64) bool { return now-at < failedFor.Milliseconds() }
	s.in[s.subject.TaskID] = s.subject.TaskID != ""
	for i := range s.following.tasks {
		if t := &s.following.tasks[i]; t.id == s.subject.TaskID || t.project == s.subject.Path && t.project != "" {
			s.tasks = append(s.tasks, t)
			s.in[t.id] = true
			for _, session := range t.sessions {
				s.in[session] = true
			}
		}
	}

	for _, w := range s.c.waiting {
		if !s.covers(w.session, "") {
			continue
		}
		r := request{w.session, s.a.waiting[w.session].title, ""}
		if asked := s.c.asks(w.session); asked != nil {
			r.title, r.body = cmp.Or(asked.told.Title, r.title), asked.told.Body
		}
		s.waiting = append(s.waiting, r)
		s.waits[w.session] = true
		s.needs += int64(len(w.requests))
	}
	here := func(r recent) bool { return s.covers(r.session, "") }
	s.working = only(s.running, func(r running) bool { return !r.waitsOnBackground && s.covers(r.session, r.parent) })
	s.works = int64(len(s.working))
	s.background = only(s.following.background, here)
	s.ended = only(s.a.ended, here)
	s.gatherTasks()

	// A session that failed or ended and that the user saw since is only listed with what it belongs to.
	failedAt := map[string]int64{}
	for _, r := range s.a.failed {
		if !here(r) || !lately(r.at) {
			continue
		}
		failedAt[r.session] = max(failedAt[r.session], r.at)
		rank := 2
		if r.session == s.subject.SessionID {
			rank = 3
		}
		s.failures = append(s.failures, outcome{r.at, cmp.Or(r.body, r.title), rank})
	}
	for _, r := range s.ended {
		line := r.body
		if s.subject.Kind == "project" {
			line = cmp.Or(r.title, r.body)
		}
		s.successes = append(s.successes, outcome{r.at, line, 2})
	}
	for _, session := range s.order {
		of := s.of[session]
		if !s.covers(session, of.parent) {
			continue
		}
		s.listed = append(s.listed, of)
		switch {
		case of.failed && active && (of.endedAt == 0 || lately(of.endedAt)):
			rank := 0
			if session == s.subject.SessionID {
				rank = 1
			}
			s.failures = append(s.failures, outcome{cmp.Or(of.endedAt, now), of.lastLine, rank})
		case !of.failed && of.endedAt > failedAt[session]:
			s.successes = append(s.successes, outcome{of.endedAt, of.lastLine, 1})
		}
	}
	for _, t := range s.tasks {
		// The one that is followed says itself how it ended.
		followed := t.id == s.subject.TaskID
		switch {
		case t.failed && (followed || t.endedAt == 0 || lately(t.endedAt)):
			rank := 2
			if followed {
				rank = 4
			}
			s.failures = append(s.failures, outcome{cmp.Or(t.endedAt, now), cmp.Or(t.line, t.title), rank})
		case !t.failed && !t.running && t.endedAt != 0 && followed:
			s.successes = append(s.successes, outcome{t.endedAt, t.line, 3})
		case !t.failed && !t.running && t.endedAt != 0:
			s.successes = append(s.successes, outcome{t.endedAt, cmp.Or(t.line, t.title), 1})
		}
	}
}

func (s *scene) gatherTasks() {
	runs := map[string]bool{}
	for _, r := range s.working {
		runs[r.session] = true
	}
	says := func(t *task, which ...map[string]bool) bool {
		return slices.ContainsFunc(which, func(in map[string]bool) bool {
			return in[t.id] || slices.ContainsFunc(t.sessions, func(session string) bool { return in[session] })
		})
	}
	needing := map[string]bool{}
	for _, t := range s.tasks {
		if !t.needsYou || says(t, s.waits) {
			continue
		}
		s.needing = append(s.needing, t)
		needing[t.id] = true
		for _, session := range t.sessions {
			needing[session] = true
		}
	}
	for _, t := range s.tasks {
		if t.running && !t.failed && !t.needsYou && !says(t, runs, s.waits, needing) {
			s.busy = append(s.busy, t)
		}
	}
	if s.subject.Kind == "project" {
		s.needs += int64(len(s.needing))
		s.works += int64(len(s.busy))
		for session := range needing {
			s.waits[session] = true
		}
		return
	}
	// The one that is followed counts only where no session of it does.
	for _, t := range s.tasks {
		if t.needsYou {
			s.needs = max(1, s.needs)
		}
		if t.running && !t.failed {
			s.works = max(1, s.works)
		}
	}
}

// first is the first of a list, or nothing.
func first[T any](list []T) (none T) {
	if len(list) > 0 {
		return list[0]
	}
	return none
}

func (r *running) current() string {
	if r.plan == nil {
		return ""
	}
	return r.plan.Current
}

func (r *running) progress(e *push.Event) {
	if r.plan != nil {
		e.Done, e.Total = &r.plan.Done, r.plan.Total
	}
}

// session fills in the card of a session. What it started itself counts as well.
func (s *scene) session(e *push.Event) {
	id := s.subject.SessionID
	of, run, asks, ended := s.about(id), first(s.working), first(s.waiting), first(s.ended)
	if i := slices.IndexFunc(s.working, func(r running) bool { return r.session == id }); i >= 0 {
		run = s.working[i]
	}
	if i := slices.IndexFunc(s.waiting, func(r request) bool { return r.session == id }); i >= 0 {
		asks = s.waiting[i]
	}
	switch e.Phase {
	case push.NeedsYou:
		e.Line = cmp.Or(asks.body, asks.title)
		run.progress(e)
	case push.Working:
		e.Line, e.Since, e.PullRequest = cmp.Or(run.current(), run.body), run.since, of.pullRequest
		run.progress(e)
	case push.Resting:
		e.Line = cmp.Or(e.Line, ended.body, of.lastLine)
		e.Files, e.PullRequest = cmp.Or(ended.changedFiles, of.files), of.pullRequest
	}
}

// workflow fills in the card of a run of a workflow.
func (s *scene) workflow(e *push.Event) {
	t, run, asks := first(s.tasks), first(s.working), first(s.waiting)
	if t == nil {
		t = &task{}
	}
	if e.Steps = t.steps; e.Steps == nil {
		e.Steps = s.about(run.session).steps
	}
	e.Done, e.Total = t.done, t.total
	run.progress(e)
	switch e.Phase {
	case push.NeedsYou:
		e.Line = cmp.Or(asks.body, run.body, t.line, asks.title)
	case push.Working:
		e.Line, e.Since = cmp.Or(run.body, run.current(), t.line), cmp.Or(run.since, t.since)
	case push.InBackground:
		e.Line = cmp.Or(e.Line, t.line)
	case push.Resting:
		e.Line = cmp.Or(e.Line, first(s.ended).body, t.line)
	}
}

// bot fills in the card of a bot.
func (s *scene) bot(e *push.Event) {
	switch e.Phase {
	case push.NeedsYou:
		e.Line = cmp.Or(s.waiting[0].body, s.waiting[0].title)
		e.Lines = s.lines(s.working, true)
	case push.Working:
		// What it has running says more than the conversation in which it was asked to.
		main := s.working[0]
		e.Line = cmp.Or(main.current(), main.body, main.title)
		if i := slices.IndexFunc(s.working, func(r running) bool { return !s.about(r.session).botMain }); i >= 0 {
			e.Line = s.working[i].title
		}
		e.Since = s.sinceWhen()
		if len(s.working) > 1 {
			e.Lines = s.lines(s.working, true)
		}
	case push.Resting:
		last := s.last(func(of *about) bool { return !of.failed && (of.lastLine != "" || of.files > 0) })
		e.Line = cmp.Or(e.Line, first(s.ended).body, last.lastLine)
		e.Files = cmp.Or(first(s.ended).changedFiles, last.files)
	}
}

// project fills in the card of a project.
func (s *scene) project(e *push.Event) {
	for _, r := range s.ended {
		e.Files += r.changedFiles
	}
	if e.Files == 0 {
		for _, of := range s.listed {
			e.Files += of.files
		}
	}
	e.PullRequest = s.last(func(of *about) bool { return of.pullRequest != 0 }).pullRequest

	// The sessions that others started come last.
	runs := slices.Clone(s.working)
	slices.SortStableFunc(runs, func(a, b running) int {
		switch {
		case a.parent == "" && b.parent != "":
			return -1
		case a.parent != "" && b.parent == "":
			return 1
		}
		return cmp.Compare(b.since, a.since)
	})
	switch e.Phase {
	case push.NeedsYou:
		asks := first(s.waiting)
		e.Line = cmp.Or(asks.body, asks.title)
		for _, t := range s.tasks {
			if t.needsYou && e.Line == "" {
				e.Line = t.line
				break
			}
		}
		e.Lines = s.lines(runs, false)
	case push.Working:
		if e.Line = first(runs).title; e.Line == "" && len(s.busy) > 0 {
			e.Line = cmp.Or(s.busy[0].title, s.busy[0].line)
		}
		e.Since = s.sinceWhen()
		e.Lines = s.lines(runs, false)
	case push.Resting:
		ended := first(s.ended)
		last := s.last(func(of *about) bool { return !of.failed && of.lastLine != "" })
		e.Line = cmp.Or(e.Line, ended.title, ended.body, last.lastLine)
	}
}

// last is the session that ended last, of those that say this.
func (s *scene) last(says func(*about) bool) *about {
	last := &about{endedAt: -1}
	for _, of := range s.listed {
		if says(of) && of.endedAt > last.endedAt {
			last = of
		}
	}
	return last
}

// sinceWhen is when the first of what runs began.
func (s *scene) sinceWhen() (since int64) {
	for _, r := range s.working {
		since = min(cmp.Or(since, r.since), r.since)
	}
	for _, t := range s.busy {
		if t.since != 0 {
			since = min(cmp.Or(since, t.since), t.since)
		}
	}
	return since
}

// lines list first what waits for the user, then what runs.
func (s *scene) lines(runs []running, project bool) (lines []push.Line) {
	for _, r := range s.waiting {
		lines = append(lines, s.line(r.session, true, project))
	}
	for _, t := range s.needing {
		lines = append(lines, t.says(true))
	}
	for _, r := range runs {
		if !s.waits[r.session] {
			lines = append(lines, s.line(r.session, false, project))
		}
	}
	for _, t := range s.busy {
		lines = append(lines, t.says(false))
	}
	return lines
}

func (s *scene) line(session string, waits, project bool) push.Line {
	var run running
	if i := slices.IndexFunc(s.working, func(r running) bool { return r.session == session }); i >= 0 {
		run = s.working[i]
	}
	var asks attention
	if asked := s.c.asks(session); asked != nil {
		asks = *asked
	}
	of, since := s.about(session), s.a.waiting[session]
	line := push.Line{ID: session, Title: cmp.Or(run.title, asks.told.Title, since.title, "Session"),
		AgentID: cmp.Or(run.agent, since.agent, asks.agent), BotID: of.bot, Steps: of.steps, Waits: waits}
	if project {
		line.Detail = cmp.Or(run.project, since.project)
	}
	if run.plan != nil {
		line.Done, line.Total = &run.plan.Done, run.plan.Total
	}
	return line
}

func (t *task) says(waits bool) push.Line {
	return push.Line{ID: t.id, Title: cmp.Or(t.title, "Workflow"), Steps: t.steps, Done: t.done, Total: t.total, Waits: waits}
}
