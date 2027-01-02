package devices

import (
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/protocol"
	"github.com/kettuai/kettu/native/core/internal/remote/state"
)

const (
	// keepFor is how long an event is kept, mostEvents how many of a device are, and mostLogs how
	// many devices, those removed included.
	keepFor    = 30 * 24 * time.Hour
	mostEvents = 500
	mostLogs   = 2000
	// titleLength is how many characters of a session's title are kept.
	titleLength = 200
	// backWithin is how soon a device is back on what counts as the same connection.
	backWithin = 10 * time.Minute
)

// What a device did, or what was done with it.
const (
	Paired          = "paired"
	Connected       = "connected"
	Renamed         = "renamed"
	WasRemoved      = "removed"
	SessionCreated  = "session-created"
	SessionArchived = "session-archived"
	SessionDeleted  = "session-deleted"
	TerminalOpened  = "terminal-opened"
	TerminalClosed  = "terminal-closed"
)

// Event is one thing a device did, never what it said or where it connected from.
type Event struct {
	At   int64  `json:"at"`
	Kind string `json:"kind"`
	// Via is how the device was added, other than by a code: account, ssh or reverse.
	Via string `json:"via,omitzero"`
	// By is who renamed the device, owner or device, or why it was removed: owner, unseen or reset.
	From string `json:"from,omitzero"`
	To   string `json:"to,omitzero"`
	By   string `json:"by,omitzero"`
	// Title is the session's at the time, null while it had none.
	SessionID   string   `json:"sessionId,omitzero"`
	Title       js.Value `json:"title,omitzero"`
	ProjectPath string   `json:"projectPath,omitzero"`
}

// left is a terminal that was open when its device's session ended.
type left struct {
	device, terminal, project string
	at                        time.Time
}

// Activity holds what each device did, by its id, the oldest first.
type Activity struct {
	file *state.File

	mu   sync.Mutex
	logs map[string][]Event
	// order is the devices of the logs, the one that did something last at the end.
	order []string

	// open counts the sessions of a device, and ended is when its last one did, both since the start.
	open  map[string]int
	ended map[string]time.Time
	left  []left
}

// OpenActivity reads activity.json in the folder of the remote connection.
func OpenActivity(folder string, log state.Log) (*Activity, error) {
	a := &Activity{logs: map[string][]Event{}, open: map[string]int{}, ended: map[string]time.Time{}}
	var err error
	a.file, err = state.Open(filepath.Join(folder, "activity.json"), log, a.data, func(fields js.Object) string {
		if !fields["devices"].IsObject() {
			return "devices is not an object"
		}
		for _, device := range fields["devices"].Members() {
			// What this version does not understand is left out: it is only for showing.
			var events []Event
			for _, item := range device.Value.Array() {
				if e, ok := readEvent(item.Object()); ok {
					events = append(events, e)
				}
			}
			if isID(device.Name) && len(events) > 0 {
				a.logs[device.Name] = events[max(0, len(events)-mostEvents):]
				a.order = append(a.order, device.Name)
			}
		}
		return ""
	})
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.prune()
	return a, nil
}

func isID(text string) bool {
	return len(text) == 32 && !slices.ContainsFunc([]byte(text), func(c byte) bool {
		return (c < '0' || c > '9') && (c < 'a' || c > 'f')
	})
}

func readEvent(fields js.Object) (e Event, ok bool) {
	if e.At, ok = timeOf(fields["at"]); !ok {
		return e, false
	}
	text := func(name string) string { text, _ := fields[name].String(); return text }
	within := func(text string, most int) bool { return text != "" && js.Len(text) <= most }
	e.Kind = text("kind")
	switch e.Kind {
	case Paired:
		if via := text("via"); via == "account" || via == "ssh" || via == "reverse" {
			e.Via = via
		}
		return e, true
	case Connected:
		return e, true
	case Renamed:
		e.From, e.To, e.By = text("from"), text("to"), text("by")
		return e, protocol.IsName(e.From) && protocol.IsName(e.To) && (e.By == "owner" || e.By == "device")
	case WasRemoved:
		e.By = text("by")
		return e, e.By == "owner" || e.By == "unseen" || e.By == "reset"
	case SessionCreated, SessionArchived, SessionDeleted:
		e.SessionID, e.Title = text("sessionId"), js.Value("null")
		if title, isText := fields["title"].String(); isText {
			if e.Title = titled(&title); cut(title) != title {
				return e, false
			}
		} else if !fields["title"].IsNull() {
			return e, false
		}
		return e, within(e.SessionID, 128)
	case TerminalOpened, TerminalClosed:
		e.ProjectPath = text("projectPath")
		return e, within(e.ProjectPath, 4096)
	}
	return e, false
}

func cut(title string) string {
	n := 0
	for i := range title {
		if n == titleLength {
			return title[:i]
		}
		n++
	}
	return title
}

func titled(title *string) js.Value {
	if title == nil {
		return js.Value("null")
	}
	return js.Value(js.Stringify(cut(*title)))
}

func (a *Activity) data() any {
	a.mu.Lock()
	defer a.mu.Unlock()
	// In their order, which a map has not.
	devices := []byte{'{'}
	for i, id := range a.order {
		if i > 0 {
			devices = append(devices, ',')
		}
		devices = append(devices, `"`+id+`":`+js.Stringify(a.logs[id])...)
	}
	return struct {
		Version int      `json:"version"`
		Devices js.Value `json:"devices"`
	}{1, append(devices, '}')}
}

// Note notes an event of now.
func (a *Activity) Note(device string, e Event) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.add(device, e, time.Now())
}

// NoteSession notes what a device did with a session, which has no title yet when title is nil.
func (a *Activity) NoteSession(device, kind, session string, title *string) {
	a.Note(device, Event{Kind: kind, SessionID: session, Title: titled(title)})
}

// add puts an event among those of its device, by its time.
func (a *Activity) add(device string, e Event, at time.Time) {
	e.At = at.UnixMilli()
	events := a.logs[device]
	i := len(events)
	for i > 0 && events[i-1].At > e.At {
		i--
	}
	events = slices.Insert(events, i, e)
	a.logs[device] = slices.Delete(events, 0, max(0, len(events)-mostEvents))
	a.order = append(slices.DeleteFunc(a.order, func(id string) bool { return id == device }), device)
	for len(a.order) > mostLogs {
		delete(a.logs, a.order[0])
		a.order = slices.Delete(a.order, 0, 1)
	}
	a.file.Changed()
}

// OpenedTerminal notes that a device opened a terminal. One that was open when its session ended, and
// that it opens again soon, was open all the time, as the connection was.
func (a *Activity) OpenedTerminal(device, terminal, project string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.settle(false)
	if !a.takeLeft(device, terminal) {
		a.add(device, Event{Kind: TerminalOpened, ProjectPath: project}, time.Now())
	}
}

// ClosedTerminal notes that a device closed a terminal.
func (a *Activity) ClosedTerminal(device, terminal, project string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.settle(false)
	a.takeLeft(device, terminal)
	a.add(device, Event{Kind: TerminalClosed, ProjectPath: project}, time.Now())
}

// LeftTerminal notes that the session of a device ended with a terminal open. That counts as closing
// it then, once the device was not back for it soon.
func (a *Activity) LeftTerminal(device, terminal, project string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.settle(false)
	a.takeLeft(device, terminal)
	a.left = append(a.left, left{device, terminal, project, wallClock()})
}

func (a *Activity) takeLeft(device, terminal string) bool {
	before := len(a.left)
	a.left = slices.DeleteFunc(a.left, func(l left) bool { return l.device == device && l.terminal == terminal })
	return len(a.left) < before
}

// settle notes as closed the terminals left open a while ago, or all.
func (a *Activity) settle(all bool) {
	now := wallClock()
	a.left = slices.DeleteFunc(a.left, func(l left) bool {
		if !all && now.Sub(l.at) < backWithin {
			return false
		}
		a.add(l.device, Event{Kind: TerminalClosed, ProjectPath: l.project}, l.at)
		return true
	})
}

// wallClock is the time without what counts on while the computer sleeps, as not all systems do.
func wallClock() time.Time { return time.Now().Round(0) }

// Opened notes that a session of a device opened: a connection, unless it has another, or had one
// just now, as over a network that fails again and again.
func (a *Activity) Opened(device string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.open[device]++
	ended, before := a.ended[device]
	if a.open[device] == 1 && !(before && wallClock().Sub(ended) < backWithin) {
		a.add(device, Event{Kind: Connected}, time.Now())
	}
}

// Ended notes that a session of a device ended.
func (a *Activity) Ended(device string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.open[device]--; a.open[device] <= 0 {
		delete(a.open, device)
		a.ended[device] = wallClock()
	}
}

// List is what a device did in the last 30 days, the newest first.
func (a *Activity) List(device string) []Event {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.settle(false)
	a.prune()
	events := append([]Event{}, a.logs[device]...)
	slices.Reverse(events)
	return events
}

func (a *Activity) prune() {
	since := time.Now().Add(-keepFor).UnixMilli()
	before := len(a.order)
	changed := false
	a.order = slices.DeleteFunc(a.order, func(id string) bool {
		events := a.logs[id]
		first := slices.IndexFunc(events, func(e Event) bool { return e.At >= since })
		if first < 0 {
			delete(a.logs, id)
			return true
		}
		changed = changed || first > 0
		a.logs[id] = slices.Delete(events, 0, first)
		return false
	})
	if changed || len(a.order) < before {
		a.file.Changed()
	}
}

// Flush writes what is not written yet. What was left open counts as closed, since this is the end.
func (a *Activity) Flush() {
	a.mu.Lock()
	a.settle(true)
	a.mu.Unlock()
	a.file.Flush()
}
