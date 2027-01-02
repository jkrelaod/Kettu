package notify

import (
	"cmp"
	"slices"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/push"
)

// activity is what goes on at this host, as the agent host lists it. 0 and "" stand for what it does not
// say. Times are in milliseconds since 1970.
type activity struct {
	running                   []running
	failed, ended, background []recent
	limit                     *limit
	waiting                   map[string]waitingSince
	// more is for the cards that follow something, and read when one needs it.
	more js.Value
	read *following
}

type running struct {
	session, agent, title string
	since                 int64
	project, body         string
	phase, activity       string
	plan                  *push.Plan
	parent                string
	// waitsOnBackground is for a turn that is only held open for what runs in the background.
	waitsOnBackground bool
}

// recent is a session whose turn ended.
type recent struct {
	session, agent, title string
	at                    int64
	body, project         string
	workedMs, exitCode    *int64
	changedFiles          int64
	// left is how many tasks it left in the background, and open that its turn is held open for them.
	left int64
	open bool
}

type limit struct {
	agent, label, plan         string
	resetsAt, paused, pausedAt int64
}

type waitingSince struct {
	agent, title, project string
	since                 int64
}

// following is what the cards need that follow something.
type following struct {
	// running and background are all there are, and background by when it ended, the latest first.
	running    []running
	background []recent
	of         map[string]*about
	// order is that of the sessions in of.
	order []string
	// These are nil where the host does not list them.
	sessions   map[string]bool
	projects   map[string]string
	bots       map[string]bot
	tasks      []task
	listsTasks bool
}

// about is what a session belongs to and how it ended.
type about struct {
	bot, botName       string
	botMain, scratch   bool
	project            string
	parent, task       string
	steps              []string
	pullRequest, files int64
	lastLine           string
	failed             bool
	endedAt            int64
}

type bot struct{ name, main string }

// task is a run of a workflow.
type task struct {
	id, title, project string
	running            bool
	needsYou, failed   bool
	steps              []string
	done               *int64
	total              int64
	line               string
	since, endedAt     int64
	sessions           []string
}

func cut(value js.Value, most int) string { return js.Cut(text(value), most) }

// whole is a number without its fraction, or 0.
func whole(value js.Value) int64 {
	n, _ := value.Number()
	return js.Int64(n)
}

// readActivity reads the list, or gives nil when it is none.
func readActivity(value js.Value) *activity {
	said := value.Object()
	if !said["running"].IsArray() || !said["error"].IsArray() || !said["ended"].IsArray() {
		return nil
	}
	a := &activity{
		running: readRunning(said["running"], 50), failed: readRecent(said["error"], 10), ended: readRecent(said["ended"], 10),
		background: readRecent(said["background"], 10), waiting: map[string]waitingSince{}, more: said["follow"],
	}
	l := said["limit"].Object()
	if agent, label := id(l["agentId"]), cut(l["label"], 60); agent != "" && label != "" {
		a.limit = &limit{agent, label, cut(l["planLabel"], 80), whole(l["resetsAt"]), max(0, whole(l["pausedSessions"])), max(0, whole(l["pausedAt"]))}
	}
	for session, value := range said["waitingMeta"].Object() {
		said := value.Object()
		agent := id(said["agentId"])
		if push.IsID(session) && agent != "" && said["title"].IsString() && said["since"].IsNumber() {
			a.waiting[session] = waitingSince{agent, cut(said["title"], 200), cut(said["project"], 120), whole(said["since"])}
		}
	}
	return a
}

func head(value js.Value, most int) []js.Value {
	list := value.Array()
	return list[:min(len(list), most)]
}

func readRunning(value js.Value, most int) (all []running) {
	for _, item := range head(value, most) {
		said := item.Object()
		r := running{
			session: id(said["sessionId"]), agent: id(said["agentId"]), title: cut(said["title"], 200), since: whole(said["turnStartedAt"]),
			project: cut(said["project"], 120), body: cut(said["body"], 300), phase: cut(said["phase"], 40), activity: cut(said["activityKind"], 40),
			parent: text(said["parentId"]), waitsOnBackground: said["waitsOnBackground"].IsTrue(),
		}
		if r.session == "" || r.agent == "" || !said["title"].IsString() || !said["turnStartedAt"].IsNumber() {
			continue
		}
		plan := said["plan"].Object()
		if total := whole(plan["total"]); plan["done"].IsNumber() && total > 0 {
			r.plan = &push.Plan{Done: whole(plan["done"]), Total: total, Current: cut(plan["current"], 200), LastCompleted: cut(plan["lastCompleted"], 200)}
		}
		all = append(all, r)
	}
	return all
}

func readRecent(value js.Value, most int) (all []recent) {
	for _, item := range head(value, most) {
		said := item.Object()
		r := recent{
			session: id(said["sessionId"]), agent: id(said["agentId"]), title: cut(said["title"], 200), at: whole(said["endedAt"]),
			body: cut(said["body"], 300), project: cut(said["project"], 120), changedFiles: said["changedFiles"].Count(),
			exitCode: atLeast(said["exitCode"], -js.MaxSafe), left: said["backgroundTasks"].Count(), open: said["turnOpen"].IsTrue(),
		}
		if r.session == "" || r.agent == "" || !said["title"].IsString() || !said["endedAt"].IsNumber() {
			continue
		}
		if worked, ok := said["workedMs"].Number(); ok && worked >= 0 {
			r.workedMs = new(js.Int64(worked))
		}
		all = append(all, r)
	}
	return all
}

func readSteps(value js.Value) (steps []string) {
	for _, item := range head(value, 100) {
		switch step := text(item); step {
		case "not_reached", "waiting", "running", "needs_you", "done", "error":
			steps = append(steps, step)
		}
	}
	return steps
}

func path(value js.Value) string {
	if text := text(value); push.IsPath(text) {
		return text
	}
	return ""
}

// The most of each that is read for the cards that follow something.
const (
	mostFollowed = 2000
	mostSessions = 10_000
	mostProjects = 1000
	mostBots     = 500
	mostTasks    = 500
)

// following gives what the cards need that follow something. All is empty where the host lists nothing.
func (a *activity) following() *following {
	if a.read != nil {
		return a.read
	}
	said := a.more.Object()
	f := &following{running: slices.Clone(a.running), background: slices.Clone(a.background), of: map[string]*about{}}
	a.read, a.more = f, nil
	seen := map[string]bool{}
	for _, r := range a.running {
		seen[r.session] = true
	}
	for _, r := range readRunning(said["running"], mostFollowed) {
		if !seen[r.session] {
			f.running, seen[r.session] = append(f.running, r), true
		}
	}
	if more := readRecent(said["background"], mostFollowed); len(more) > 0 {
		clear(seen)
		for _, r := range a.background {
			seen[r.session] = true
		}
		for _, r := range more {
			if !seen[r.session] {
				f.background, seen[r.session] = append(f.background, r), true
			}
		}
		slices.SortStableFunc(f.background, func(a, b recent) int { return cmp.Compare(b.at, a.at) })
	}
	for _, member := range said["bySession"].Members() {
		if len(f.order) == mostFollowed {
			break
		}
		if !push.IsID(member.Name) || !member.Value.IsObject() {
			continue
		}
		said := member.Value.Object()
		f.of[member.Name] = &about{
			bot: id(said["botId"]), botName: cut(said["botName"], 120), botMain: said["botMain"].IsTrue(), scratch: said["scratch"].IsTrue(),
			project: path(said["projectPath"]), parent: id(said["parentId"]), task: id(said["taskId"]), steps: readSteps(said["steps"]),
			pullRequest: said["pullRequest"].Count(), files: said["files"].Count(), lastLine: cut(said["lastLine"], 300),
			failed: said["failed"].IsTrue(), endedAt: max(0, whole(said["endedAt"])),
		}
		f.order = append(f.order, member.Name)
	}
	if list := said["sessions"]; list.IsArray() {
		f.sessions = map[string]bool{}
		for _, item := range head(list, mostSessions) {
			f.sessions[id(item)] = true
		}
	}
	if list := said["projects"]; list.IsObject() {
		f.projects = map[string]string{}
		for _, member := range list.Members() {
			if name := member.Value.Object()["name"]; len(f.projects) < mostProjects && push.IsPath(member.Name) && name.IsString() {
				f.projects[member.Name] = cut(name, 120)
			}
		}
	}
	if list := said["bots"]; list.IsObject() {
		f.bots = map[string]bot{}
		for _, member := range list.Members() {
			if said := member.Value.Object(); len(f.bots) < mostBots && push.IsID(member.Name) && said["name"].IsString() {
				f.bots[member.Name] = bot{cut(said["name"], 120), id(said["mainSessionId"])}
			}
		}
	}
	f.listsTasks = said["tasks"].IsObject()
	for _, member := range said["tasks"].Members() {
		said := member.Value.Object()
		status := text(said["status"])
		if len(f.tasks) == mostTasks || !push.IsID(member.Name) || !said["title"].IsString() || status != "running" && status != "done" {
			continue
		}
		t := task{
			id: member.Name, title: cut(said["title"], 200), project: path(said["projectPath"]), running: status == "running",
			needsYou: said["needsYou"].IsTrue(), failed: said["error"].IsTrue(), steps: readSteps(said["steps"]), line: cut(said["line"], 300),
			since: max(0, whole(said["since"])), endedAt: max(0, whole(said["endedAt"])),
		}
		if done := atLeast(said["done"], 0); done != nil && said["total"].Count() > 0 {
			t.done, t.total = done, said["total"].Count()
		}
		for _, item := range head(said["sessionIds"], 100) {
			if session := id(item); session != "" {
				t.sessions = append(t.sessions, session)
			}
		}
		f.tasks = append(f.tasks, t)
	}
	return f
}

func (f *following) task(id string) *task {
	if i := slices.IndexFunc(f.tasks, func(t task) bool { return t.id == id }); i >= 0 {
		return &f.tasks[i]
	}
	return nil
}

// about is never nil.
func (f *following) about(session string) *about {
	if about := f.of[session]; about != nil {
		return about
	}
	return &about{}
}
