package server

import "github.com/kettuai/kettu/native/core/internal/js"

const (
	// mostTitles is how many titles are kept, twice: the ones told lately and those before them.
	mostTitles = 5000
	// mostLists is how many answers are looked through for titles at once.
	mostLists = 16
)

// titles are those of the sessions the device was told last, so that its activity has the title a session
// had then. A title is nil while the session has none.
type titles struct {
	asks          map[int64]bool
	lately, older map[string]*string
}

func (t *titles) of(session string) *string {
	if title, ok := t.lately[session]; ok {
		return title
	}
	return t.older[session]
}

// asked looks whether a request's answer will have titles.
func (t *titles) asked(m message) {
	switch m.method {
	case "sessions.list", "sessions.listArchived", "sessions.summary":
		if len(t.asks) < mostLists {
			if t.asks == nil {
				t.asks = map[int64]bool{}
			}
			t.asks[m.id] = true
		}
	}
}

// answered reads the titles of an answer that has some.
func (t *titles) answered(m message) {
	if !t.asks[m.id] {
		return
	}
	delete(t.asks, m.id)
	if m.kind != "response" {
		return
	}
	t.keepAll(m.result)
	if !m.result.IsObject() {
		return
	}
	// What changed in a list since the device had it, a page of a list, or one session with its like.
	fields := m.result.Fields("full", "changed", "removed", "items", "summary", "related")
	if fields[0].IsTrue() {
		t.lately, t.older = nil, nil
	}
	t.keepAll(fields[1])
	for _, removed := range fields[2].Array() {
		t.forget(removed)
	}
	for _, item := range fields[3].Array() {
		t.keep(item.Fields("summary")[0])
	}
	t.keep(fields[4])
	t.keepAll(fields[5])
}

// event reads the titles of an event.
func (t *titles) event(event js.Value) {
	fields := event.Fields("type", "summary", "sessionId")
	switch kind, _ := fields[0].String(); kind {
	case "session.summary":
		t.keep(fields[1])
	case "session.removed":
		t.forget(fields[2])
	}
}

// titleOf is a title, or nil for anything else.
func titleOf(v js.Value) *string {
	if title, ok := v.String(); ok {
		return &title
	}
	return nil
}

func (t *titles) keepAll(summaries js.Value) {
	for _, summary := range summaries.Array() {
		t.keep(summary)
	}
}

func (t *titles) keep(summary js.Value) {
	fields := summary.Fields("id", "title")
	id, ok := fields[0].String()
	title := titleOf(fields[1])
	if !ok || title == nil && !(fields[1].Exists() && fields[1].IsNull()) {
		return
	}
	if len(t.lately) >= mostTitles {
		t.lately, t.older = nil, t.lately
	}
	if t.lately == nil {
		t.lately = map[string]*string{}
	}
	t.lately[id] = title
}

func (t *titles) forget(id js.Value) {
	session, _ := id.String()
	delete(t.lately, session)
	delete(t.older, session)
}
