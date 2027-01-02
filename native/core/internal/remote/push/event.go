package push

import (
	"github.com/kettuai/kettu/native/core/internal/js"
)

// What an event is about.
const (
	Permission    = "permission" // A request waits for an answer.
	TurnEnded     = "turn-ended"
	Failed        = "error"
	RoutineEnded  = "routine-ended"
	RoutinePaused = "routine-paused" // The routines of an agent paused near a limit.
	PlanLimit     = "plan-limit"
	DeviceRequest = "device-request" // A device of the account asks to be added.
	DeviceJoined  = "device-joined"
	Withdraw      = "withdraw" // The notification of this tag no longer applies.

	// What a card on the lock screen shows.
	Waiting   = "waiting"
	Running   = "running"
	Limit     = "limit"
	Following = "follow"
	card      = "activity" // What stays the same while a card is there.
)

// The phases of a card that follows something.
const (
	Working      = "working"
	NeedsYou     = "needsYou"
	InBackground = "background"
	Done         = "done"
	WentWrong    = "failed"
	Resting      = "resting"
)

// Event is what a device is told. Each kind has some of the fields.
type Event struct {
	Title string `json:"title,omitzero"`
	Body  string `json:"body,omitzero"`
	Kind  string `json:"kind"`

	// Count is how many requests wait, or how much a card that follows something counts.
	Count     *int64 `json:"count,omitzero"`
	Phase     string `json:"phase,omitzero"`
	SessionID string `json:"sessionId,omitzero"`
	AgentID   string `json:"agentId,omitzero"`
	DeviceID  string `json:"deviceId,omitzero"`
	// RequestID is a string for what an agent asks, and a number for a device that asks to be added.
	RequestID   any         `json:"requestId,omitzero"`
	InboxItemID string      `json:"inboxItemId,omitzero"`
	LimitLevel  string      `json:"limitLevel,omitzero"`
	Actions     *Actions    `json:"actions,omitzero"`
	ActionKind  string      `json:"actionKind,omitzero"`
	Quick       *QuickPicks `json:"quickOptions,omitzero"`
	Parts       *Parts      `json:"parts,omitzero"`

	// Since is when it started to wait or to work.
	Since       int64  `json:"since,omitzero"`
	DiffAdded   *int64 `json:"diffAdded,omitzero"`
	DiffRemoved *int64 `json:"diffRemoved,omitzero"`

	TurnStartedAt int64  `json:"turnStartedAt,omitzero"`
	ActivityKind  string `json:"activityKind,omitzero"`
	RunningCount  int    `json:"runningCount,omitzero"`
	Plan          *Plan  `json:"plan,omitzero"`
	Project       string `json:"project,omitzero"`
	Rows          []Row  `json:"rows,omitempty"`
	RowCount      int    `json:"rowCount,omitzero"`

	WorkedMs     *int64 `json:"workedMs,omitzero"`
	ChangedFiles int64  `json:"changedFiles,omitzero"`
	ExitCode     *int64 `json:"exitCode,omitzero"`
	// WaitsOnBackground is for a reply that is in while the tasks it left behind still run.
	WaitsOnBackground bool  `json:"waitsOnBackground,omitzero"`
	BackgroundTasks   int64 `json:"backgroundTasks,omitzero"`

	Label          string `json:"label,omitzero"`
	PlanLabel      string `json:"planLabel,omitzero"`
	ResetsAt       int64  `json:"resetsAt,omitzero"`
	PausedSessions int64  `json:"pausedSessions,omitzero"`
	// PausedAt is not sent.
	PausedAt int64 `json:"-"`

	Line        string   `json:"line,omitzero"`
	Lines       []Line   `json:"lines,omitempty"`
	Done        *int64   `json:"done,omitzero"`
	Total       int64    `json:"total,omitzero"`
	Steps       []string `json:"steps,omitempty"`
	Files       int64    `json:"files,omitzero"`
	PullRequest int64    `json:"pullRequest,omitzero"`

	// Redacted says that the user keeps details off the lock screen.
	Redacted bool `json:"redacted,omitzero"`
}

// Actions are the answers a notification offers, each good once.
type Actions struct {
	Allow Answer  `json:"allow"`
	Deny  *Answer `json:"deny,omitzero"`
}

// Answer is one of them, by the agent's own name for it.
type Answer struct {
	OptionID string `json:"optionId"`
	Label    string `json:"label"`
}

// QuickPicks are up to three options to pick from on a card.
type QuickPicks struct {
	// Target is what they answer, question or permission.
	Target        string  `json:"target"`
	Total         int64   `json:"total"`
	QuestionCount int64   `json:"questionCount"`
	MultiSelect   bool    `json:"multiSelect"`
	Items         []Quick `json:"items"`
}

// Quick is one of them.
type Quick struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Style string `json:"style"`
}

// Plan is how far the plan of a turn is.
type Plan struct {
	Done          int64  `json:"done"`
	Total         int64  `json:"total"`
	Current       string `json:"current,omitzero"`
	LastCompleted string `json:"lastCompleted,omitzero"`
}

// Row is a bot, a project or a session of its own with what runs in it.
type Row struct {
	Kind    string `json:"kind"`
	ID      string `json:"id"`
	Name    string `json:"name"`
	Count   int    `json:"count"`
	AgentID string `json:"agentId,omitzero"`
}

// Line is a session or a workflow in a card that follows something.
type Line struct {
	ID      string   `json:"id"`
	Title   string   `json:"title"`
	Detail  string   `json:"detail,omitzero"`
	AgentID string   `json:"agentId,omitzero"`
	BotID   string   `json:"botId,omitzero"`
	Steps   []string `json:"steps,omitempty"`
	Done    *int64   `json:"done,omitzero"`
	Total   int64    `json:"total,omitzero"`
	Waits   bool     `json:"waits"`
}

// Parts are what a notification's text is made of, so that a device can word it in its own language.
// They say nothing of what may be allowed.
type Parts struct {
	Kind            string `json:"kind"`
	Command         string `json:"command,omitzero"`
	MoreLines       int64  `json:"moreLines,omitzero"`
	File            string `json:"file,omitzero"`
	MoreFiles       int64  `json:"moreFiles,omitzero"`
	AgentWords      string `json:"agentWords,omitzero"`
	Tool            string `json:"tool,omitzero"`
	Question        string `json:"question,omitzero"`
	Session         string `json:"session,omitzero"`
	Done            bool   `json:"done,omitzero"`
	Reply           string `json:"reply,omitzero"`
	Reason          string `json:"reason,omitzero"`
	ChangedFiles    int64  `json:"changedFiles,omitzero"`
	BackgroundTasks int64  `json:"backgroundTasks,omitzero"`
}

// ReadParts reads what another process sent, with the fields that are known here, or gives nil.
func ReadParts(value js.Value) *Parts {
	said := value.Object()
	text := func(name string) string {
		text, _ := said[name].String()
		if js.Len(text) > MaxBody {
			return ""
		}
		return text
	}
	p := &Parts{}
	switch p.Kind, _ = said["kind"].String(); p.Kind {
	case "run":
		p.Command, p.AgentWords = text("command"), text("agentWords")
		if p.Command != "" {
			p.MoreLines = said["moreLines"].Count()
		}
	case "edit", "delete", "move":
		p.File, p.AgentWords = text("file"), text("agentWords")
		if p.File != "" {
			p.MoreFiles = said["moreFiles"].Count()
		}
	case "use":
		if p.Tool = text("tool"); p.Tool == "" {
			return nil
		}
	case "ask":
		if p.Question = text("question"); p.Question == "" {
			return nil
		}
	case Permission:
	case TurnEnded:
		if p.Session = text("session"); p.Session == "" {
			return nil
		}
		p.Done, p.Reply = said["done"].IsTrue(), text("reply")
		switch reason := text("reason"); reason {
		case "end_turn", "max_tokens", "max_turn_requests", "refusal", "cancelled":
			p.Reason = reason
		}
		p.ChangedFiles, p.BackgroundTasks = said["changedFiles"].Count(), said["backgroundTasks"].Count()
	default:
		return nil
	}
	return p
}
