package outbox

import (
	"strings"
	"time"

	"github.com/kettuai/kettu/native/core/internal/js"
)

// priority is which messages go first while several wait.
type priority byte

const (
	// high is for small answers and patches, and for what steers the connection.
	high priority = iota
	normal
	// bulk is for what is long, and for the bytes of files.
	bulk
)

// Trace says where a message comes from, for its place in the line and for the log.
type Trace struct {
	// Answers tells the answer to a request from an event.
	Answers bool
	// Name is the request's method, or the event's type.
	Name string
	// Session and Terminal are those the request named, or the event is about.
	Session, Terminal string
	// Error is the code of an answer that is an error.
	Error string
	// Started is when the request was read, or the event came.
	Started time.Time
}

// entry is a message with what decides its place in the line.
type entry struct {
	// text is one JSON value. A message without is data of a stream.
	text js.Value
	data []byte
	// stream is the one the message belongs to, or 0.
	stream uint32
	size   int

	priority priority
	// urgent messages are high however long they are.
	urgent bool
	// answer is set for the answer to a request.
	answer bool
	// session is the one a batch of patches, an answer or an event is about.
	session string
	// outputOf is the terminal an event is about, and answerFor the one an answer is about.
	outputOf, answerFor string
	// key is the state the message says the whole of, of which only the newest matters.
	key string
	// revision is set for an event that brings the device's session list up to a revision.
	revision bool
	batch    *batch
	resync   bool

	// seq is its number once it was written, from 1.
	seq     int64
	written bool

	trace  Trace
	queued time.Time
	// ahead is how many bytes waited before it, and merged how many messages it stands for.
	ahead, merged int
}

// anyTerminal is for an answer that may be about all terminals, as a list of them is.
const anyTerminal = "\x00"

// read reads an event, or one of the connection's own messages.
func read(text js.Value) *entry {
	e := &entry{text: text, size: len(text)}
	fields := text.Fields("type", "event", "stream")
	switch kind, _ := fields[0].String(); kind {
	case "event":
		if fields[1].IsObject() {
			e.readEvent(fields[1])
		}
	case "stream.end", "stream.cancel":
		stream, _ := fields[2].SafeInteger()
		e.stream = uint32(stream)
	case "addresses", "terminal", "renamed", "host.renamed":
		e.key, e.urgent = kind, true
	case "resync", "relay", "notifications.withdrawn":
		e.urgent = true
	}
	return e
}

func (e *entry) readEvent(event js.Value) {
	fields := event.Fields("type", "sessionId", "summary", "batch", "rev", "id", "info")
	kind, _ := fields[0].String()
	summary := fields[2].Fields("id", "permissionCount", "attention")
	for _, id := range []js.Value{fields[1], fields[3].Fields("sessionId")[0], summary[0]} {
		if id.IsString() {
			e.session, _ = id.String()
			break
		}
	}
	e.trace = Trace{Name: kind, Session: e.session}
	e.key = stateKey(kind, event)
	switch {
	case kind == "session.patches":
		if e.batch = batchOf(fields[3]); e.batch != nil {
			e.session = e.batch.session
		}
	case kind == "session.summary" || kind == "session.side":
		count, _ := summary[1].Number()
		attention, _ := summary[2].String()
		e.urgent = count > 0 || attention == "permission"
	case kind == "session.removed" || kind == "workflows.suggestion":
		e.urgent = true
	case strings.HasPrefix(kind, "terminal."):
		id := fields[5]
		if id.IsNull() {
			id = fields[6].Fields("id")[0]
		}
		e.outputOf, _ = id.String()
	}
	e.revision = (kind == "session.summary" || kind == "session.removed") && fields[4].IsNumber()
}

// answerTo is the answer to a request; result is what it holds, unless it is an error.
func answerTo(text, result js.Value, trace Trace) *entry {
	trace.Answers = true
	e := &entry{text: text, size: len(text), answer: true, session: trace.Session, trace: trace}
	if strings.HasPrefix(trace.Name, "terminals.") {
		if e.answerFor = trace.Terminal; e.answerFor == "" {
			e.answerFor = anyTerminal
			if made, ok := result.Fields("id")[0].String(); ok {
				e.answerFor = made
			}
		}
	}
	return e
}

// isReading tells the requests that show a session, whose answers pass the long ones of others.
func isReading(method string) bool {
	switch method {
	case "sessions.open", "sessions.snapshot", "sessions.page", "sessions.pageWindow", "sessions.entry":
		return true
	}
	return false
}

// stateKey names what an event says the whole of, when the newest one makes those before it
// worthless; empty for one whose every message matters.
func stateKey(kind string, event js.Value) string {
	named := func(prefix string, id js.Value) string {
		if text, ok := id.String(); ok {
			return prefix + ":" + text
		}
		return ""
	}
	of := func(name string) js.Value { return event.Fields(name)[0] }
	within := func(name, id string) js.Value { return of(name).Fields(id)[0] }
	switch kind {
	case "projects.changed", "projects.folderChangeChanged", "environment.changed",
		"proxy.healthChanged", "git.tools", "star.changed", "usage.changed", "usage.status",
		"idleRelease.changed", "providers.changed", "protocolBridge.changed", "artifacts.changed",
		"memory.changed", "cards.changed", "workflows.changed", "remote.changed", "sharing.changed",
		"updates.changed", "diagnostics.changed", "themes.changed":
		return kind
	case "session.summary", "session.side":
		return named("session", within("summary", "id"))
	case "session.removed":
		return named("session", of("sessionId"))
	case "session.returned":
		if id := of("sessionId"); id.Exists() && id.IsNull() {
			return "returned"
		}
		return named("returned", of("sessionId"))
	case "session.returnedCleared":
		return named("returnedCleared", of("sessionId"))
	case "session.viewers":
		return named("viewers", of("sessionId"))
	case "browser.tabs":
		return named("browser.tabs", of("sessionId"))
	case "agent.status":
		return named("agent", within("status", "id"))
	case "agent.removed":
		return named("agent", of("agentId"))
	case "agent.options":
		return named("agent.options", within("options", "agentId"))
	case "agentProviders.changed":
		return named("agentProviders", of("agentId"))
	case "git.changed":
		return named("git", within("status", "projectPath"))
	case "git.pr":
		return named("git.pr", of("projectPath"))
	case "git.reference":
		return named("git.reference", of("url"))
	case "files.changed":
		return named("files", of("projectPath"))
	case "artifacts.version", "artifacts.seen", "artifacts.writing", "artifacts.activity", "artifacts.comments":
		return named(kind, of("id"))
	case "routine.changed":
		return named("routine", within("routine", "id"))
	case "routine.removed":
		return named("routine", of("routineId"))
	case "routine.run":
		return named("routine.run", within("run", "id"))
	case "task.changed":
		return named("task", within("task", "id"))
	case "task.removed":
		return named("task", of("taskId"))
	case "workflows.suggestion":
		return named("workflows.suggestion", within("suggestion", "id"))
	case "agentInbox.changed":
		if key := named("agentInbox", within("item", "id")); key != "" {
			return key
		}
		if key := named("agentInbox", of("removedId")); key != "" {
			return key
		}
		if of("muted").IsArray() {
			return "agentInbox:muted"
		}
	case "reminder.changed":
		if id := within("reminder", "id"); !id.IsNull() {
			return named("reminder", id)
		}
		return named("reminder", of("removedId"))
	}
	return ""
}
