package notify

import (
	"cmp"
	"slices"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/push"
)

const (
	// mostText is the longest title or text taken.
	mostText = 4000
	// mostFront is the most devices that can have had a session in front.
	mostFront = 1000
)

// attention is something that needs the user.
type attention struct {
	// told is what a notification says of it, and subject what that is about: a newer one of the same
	// subject takes its place.
	told    push.Event
	subject string
	at      int64
	// session is "" for what is about an agent: its routines paused, or a limit.
	session, agent string
	// request is the one that waits, "" where none is named.
	request string
	// reminder is for a session's reminder that came due. It waits for the user as a request does.
	reminder bool

	diffAdded, diffRemoved *int64

	// front says that the session was in front of someone then, and local whether that was a window of
	// this computer, where it is known. devices are those that had it in front.
	front   bool
	local   *bool
	devices []string
}

func text(value js.Value) string {
	text, _ := value.String()
	return text
}

// id reads an id, or gives "".
func id(value js.Value) string {
	if text := text(value); push.IsID(text) {
		return text
	}
	return ""
}

// atLeast reads a whole number from least on, or gives nil.
func atLeast(value js.Value, least int64) *int64 {
	if n, ok := value.SafeInteger(); ok && n >= least {
		return &n
	}
	return nil
}

func reminderOf(session string) string { return "reminder:" + session }

// readAttention reads what the agent host says, or gives nil when it is none.
func (c *Center) readAttention(value js.Value) *attention {
	said := value.Object()
	kind := text(said["kind"])
	title, body := text(said["title"]), text(said["body"])
	if !said["title"].IsString() || !said["body"].IsString() || js.Len(title) > mostText || js.Len(body) > mostText {
		return nil
	}
	a := &attention{told: push.Event{Title: title, Body: body, Kind: kind}, agent: id(said["agentId"])}
	a.told.AgentID = a.agent
	switch kind {
	case push.RoutinePaused, push.PlanLimit:
		if a.agent == "" {
			return nil
		}
		a.subject = "routines:" + a.agent
		if kind == push.PlanLimit {
			a.subject = "limit:" + cmp.Or(id(said["key"]), a.agent)
			switch level := text(said["level"]); level {
			case "near":
				a.told.LimitLevel = "warning"
			case "reached", "reset":
				a.told.LimitLevel = level
			}
		}
	case push.Permission, push.TurnEnded, push.Failed, push.RoutineEnded:
		if a.session = id(said["sessionId"]); a.session == "" {
			return nil
		}
		a.subject, a.told.SessionID = a.session, a.session
		if parts := push.ReadParts(said["parts"]); parts != nil && kind == push.TurnEnded == (parts.Kind == push.TurnEnded) &&
			(kind == push.TurnEnded || kind == push.Permission) {
			a.told.Parts = parts
		}
	default:
		return nil
	}
	switch kind {
	case push.TurnEnded:
		a.told.InboxItemID = id(said["inboxItemId"])
		if a.told.ChangedFiles = said["changedFiles"].Count(); a.told.ChangedFiles > 10_000 {
			a.told.ChangedFiles = 0
		}
		if left := said["backgroundTasks"].Count(); left > 0 {
			a.told.Body = c.Texts.Count("push.stillRunning", left, "body", body)
		}
		if a.reminder = said["reminder"].IsObject() || said["reminder"].IsArray(); a.reminder {
			a.subject = reminderOf(a.session)
		}
	case push.Permission:
		a.readRequest(said["request"].Object())
	}
	front := said["front"].Object()
	a.front = front["any"].IsTrue()
	if local := front["local"]; local.IsBool() {
		a.local = new(local.IsTrue())
	}
	devices := front["devices"].Array()
	for _, device := range devices[:min(len(devices), mostFront)] {
		if device := id(device); device != "" {
			a.devices = append(a.devices, device)
		}
	}
	return a
}

func (a *attention) readRequest(said js.Object) {
	if a.request = id(said["id"]); a.request == "" {
		return
	}
	a.told.RequestID = a.request
	if allow := readAnswer(said["allow"]); allow != nil {
		a.told.Actions = &push.Actions{Allow: *allow, Deny: readAnswer(said["deny"])}
	}
	switch kind := text(said["actionKind"]); kind {
	case "execute", "edit", "review", "question":
		a.told.ActionKind = kind
	}
	a.told.Quick = readQuick(said["quickOptions"])
	a.diffAdded, a.diffRemoved = atLeast(said["diffAdded"], 0), atLeast(said["diffRemoved"], 0)
}

func readAnswer(value js.Value) *push.Answer {
	said := value.Object()
	option, name := id(said["optionId"]), id(said["name"])
	if option == "" || name == "" {
		return nil
	}
	return &push.Answer{OptionID: option, Label: name}
}

func readQuick(value js.Value) *push.QuickPicks {
	said := value.Object()
	q := &push.QuickPicks{Target: text(said["target"]), MultiSelect: said["multiSelect"].IsTrue(), Items: []push.Quick{}}
	if q.Target != "question" && q.Target != "permission" {
		return nil
	}
	items := said["items"].Array()
	for _, item := range items[:min(len(items), 3)] {
		said := item.Object()
		quick := push.Quick{ID: id(said["id"]), Label: js.Cut(js.Trim(text(said["label"])), 80), Style: text(said["style"])}
		if quick.ID == "" || quick.Label == "" {
			continue
		}
		if !slices.Contains([]string{"recommended", "allow", "deny"}, quick.Style) {
			quick.Style = "normal"
		}
		q.Items = append(q.Items, quick)
	}
	q.Total, q.QuestionCount = int64(len(q.Items)), 1
	if total := atLeast(said["total"], q.Total); total != nil {
		q.Total = *total
	}
	if count := atLeast(said["questionCount"], 1); count != nil {
		q.QuestionCount = *count
	}
	if q.Total == 0 && q.QuestionCount == 1 {
		return nil
	}
	return q
}

// waits is a session with the requests that wait in it.
type waits struct {
	session  string
	requests []string
}

// readWaiting reads what waits for an answer, in order; ok is false when it is not that.
func readWaiting(value js.Value) (all []waits, ok bool) {
	if !value.IsObject() {
		return nil, false
	}
	for _, member := range value.Members() {
		w := waits{session: member.Name}
		if !push.IsID(w.session) || !member.Value.IsArray() {
			return nil, false
		}
		for _, item := range member.Value.Array() {
			request := id(item)
			if request == "" {
				return nil, false
			}
			w.requests = append(w.requests, request)
		}
		if len(w.requests) > 0 {
			all = append(all, w)
		}
	}
	return all, true
}
