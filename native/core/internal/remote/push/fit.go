package push

import (
	"iter"
	"slices"

	"github.com/kettuai/kettu/native/core/internal/js"
)

// The longest texts a notification shows.
const (
	MaxTitle = 120
	MaxBody  = 400
)

// The most rows and lines on a card.
const (
	MaxRows  = 3
	MaxLines = 3
)

// private is the event without what may not show on a lock screen: its text, and the answers, which
// would ask to see what they answer.
func (e Event) private() Event {
	switch e.Kind {
	case Permission:
		kept := Event{Kind: e.Kind, SessionID: e.SessionID, RequestID: e.RequestID}
		if e.ActionKind == "question" {
			kept.ActionKind = e.ActionKind
		}
		return kept
	case TurnEnded, Failed, RoutineEnded:
		return Event{Kind: e.Kind, SessionID: e.SessionID}
	}
	e.Title, e.Body = "", ""
	return e
}

// unsaid is the event without the answers that allow something, for a notification that does not say
// all of what they would allow.
func (e Event) unsaid() Event {
	if e.Kind == Permission {
		e.Actions = nil
		if e.Quick != nil && e.Quick.Target != "question" {
			e.Quick = nil
		}
	}
	return e
}

func (e Event) text(title, body int) Event {
	e.Title, e.Body = js.Clip(e.Title, title), js.Clip(e.Body, body)
	return e
}

func (e Event) bare() Event {
	e.Title, e.Body, e.Parts = "", "", nil
	return e
}

// alert gives ever shorter versions of a notification, the first that fits being the one to send. The
// parts repeat the text, so they go first.
func (e Event) alert(details bool) iter.Seq[Event] {
	return func(yield func(Event) bool) {
		if !details {
			yield(e.private())
			return
		}
		said := e.text(MaxTitle, MaxBody)
		if said.Body != e.Body {
			said = said.unsaid()
		}
		if said.Parts != nil {
			if !yield(said) {
				return
			}
			// The reply is the body again.
			if said.Parts.Kind == TurnEnded && said.Parts.Reply != "" {
				parts := *said.Parts
				parts.Reply = ""
				shorter := said
				if shorter.Parts = &parts; !yield(shorter) {
					return
				}
			}
			said.Parts = nil
		}
		if yield(said) {
			yield(e.unsaid().bare())
		}
	}
}

// browser does so for a browser, which shows the text as it is.
func (e Event) browser(details bool) iter.Seq[Event] {
	return func(yield func(Event) bool) {
		if !details {
			e = e.private()
		}
		said := e.text(MaxTitle, MaxBody)
		if said.Parts = nil; yield(said) {
			yield(e.bare())
		}
	}
}

// card does so for a card.
func (e Event) card(details, rows bool) iter.Seq[Event] {
	return func(yield func(Event) bool) {
		switch {
		case e.Kind == Following && !details:
			yield(Event{Kind: e.Kind, Phase: e.Phase, Count: e.Count, Redacted: true})
		case e.Kind == Following:
			for step := range 5 {
				if !yield(e.followed(step)) {
					return
				}
			}
		case !details:
			yield(e.hidden())
		default:
			whole := e.shorter(0)
			if !rows {
				whole.Rows, whole.RowCount = nil, 0
			}
			if !yield(whole) {
				return
			}
			for step := range 6 {
				next := e.shorter(step)
				next.Parts, next.Rows, next.RowCount = nil, nil, 0
				if !yield(next) {
					return
				}
			}
		}
	}
}

// hidden is a card's state without what the user keeps off the lock screen.
func (e Event) hidden() Event {
	kept := Event{Kind: e.Kind}
	switch e.Kind {
	case Waiting:
		kept.Count = e.Count
	case Running:
		kept.SessionID, kept.TurnStartedAt, kept.RunningCount = e.SessionID, e.TurnStartedAt, e.RunningCount
	case TurnEnded:
		kept.SessionID, kept.Redacted = e.SessionID, e.WaitsOnBackground
		kept.WaitsOnBackground, kept.BackgroundTasks = e.WaitsOnBackground, e.BackgroundTasks
	case Limit:
		e.PlanLabel, e.Label = "", js.Clip(e.Label, 40)
		return e
	default:
		kept.SessionID = e.SessionID
	}
	return kept
}

// shorter is a card's state at a step of 0 to 5: the texts get shorter, then what is least needed
// goes. What allows a request goes only with the whole of its body, which says what it allows.
func (e Event) shorter(step int) Event {
	title, body := [...]int{MaxTitle, 80, 50, 40, 40, 40}[step], [...]int{MaxBody, 140, 80, 80, 80, 80}[step]
	whole := e.Body != "" && step <= 2 && js.Len(e.Body) <= body
	e = e.text(title, body)
	e.Project = js.Clip(e.Project, 80)
	if step > 1 {
		e.Project, e.Since, e.DiffAdded, e.DiffRemoved = "", 0, nil, nil
	}
	if step > 2 {
		e.Body, e.ActivityKind = "", ""
	}
	if step > 4 {
		e.RequestID = nil
	}
	if !whole {
		e.Actions, e.Parts = nil, nil
	}
	if step > 3 || !whole && e.Quick != nil && e.Quick.Target != "question" {
		e.Quick = nil
	}
	if step > 1 {
		label := 24
		if step > 2 {
			label = 16
		}
		e.Actions, e.Quick = e.Actions.clipped(label), e.Quick.clipped(label)
	}
	if e.Plan != nil {
		plan := Plan{Done: e.Plan.Done, Total: e.Plan.Total}
		text := 120
		if step > 0 {
			text = 64
		}
		if step <= 2 {
			plan.Current = js.Clip(e.Plan.Current, text)
		}
		if step <= 1 {
			plan.LastCompleted = js.Clip(e.Plan.LastCompleted, text)
		}
		e.Plan = &plan
	}
	e.Rows = slices.Clone(e.Rows[:min(len(e.Rows), MaxRows)])
	for i := range e.Rows {
		e.Rows[i].Name = js.Clip(e.Rows[i].Name, 60)
	}
	e.Label, e.PlanLabel = js.Clip(e.Label, 40), js.Clip(e.PlanLabel, 60)
	return e
}

func (a *Actions) clipped(label int) *Actions {
	if a == nil {
		return nil
	}
	clipped := *a
	clipped.Allow.Label = js.Clip(a.Allow.Label, label)
	if a.Deny != nil {
		clipped.Deny = &Answer{a.Deny.OptionID, js.Clip(a.Deny.Label, label)}
	}
	return &clipped
}

func (q *QuickPicks) clipped(label int) *QuickPicks {
	if q == nil {
		return nil
	}
	clipped := *q
	clipped.Items = slices.Clone(q.Items)
	for i := range clipped.Items {
		clipped.Items[i].Label = js.Clip(q.Items[i].Label, label)
	}
	return &clipped
}

// followed is the state of a card that follows something, at a step of 0 to 4.
func (e Event) followed(step int) Event {
	e.Line = js.Clip(e.Line, [...]int{160, 160, 80, 40, 0}[step])
	if step == 0 {
		e.Lines = slices.Clone(e.Lines[:min(len(e.Lines), MaxLines)])
		for i := range e.Lines {
			e.Lines[i].Title, e.Lines[i].Detail = js.Clip(e.Lines[i].Title, 80), js.Clip(e.Lines[i].Detail, 60)
		}
	} else {
		e.Lines = nil
	}
	if step > 1 {
		e.Steps, e.PullRequest = nil, 0
	}
	if step > 2 {
		e.Files = 0
	}
	if step > 3 {
		e.Line, e.Since, e.Done, e.Total = "", 0, nil, 0
	}
	return e
}
