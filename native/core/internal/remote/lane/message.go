// Package lane carries many two-way byte streams over one connection of their own, beside the one
// of a device's sessions: port forwards, file transfers, what plugins send each other. Each stream
// has its own credit, so that one nobody reads from holds no other up.
package lane

import (
	"encoding/json/v2"
	"regexp"
	"strings"
	"unicode/utf16"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/rpc"
)

const (
	// DefaultWindow is how many bytes a side takes before it gives new credit.
	DefaultWindow = 512 << 10
	// MaxWindow is the most credit a stream may have.
	MaxWindow = 2 << 20
	// MaxStreams is how many streams one connection carries at once.
	MaxStreams = 128

	maxMeta    = 16 << 10
	maxMessage = 1024
	maxStream  = 1<<32 - 1
)

// Target is what a stream is for: a service of Kettu's own, or a channel of a plugin.
type Target struct {
	Kind    string `json:"kind"`
	Service string `json:"service,omitzero"`
	Plugin  string `json:"pluginId,omitzero"`
	Channel string `json:"channel,omitzero"`
}

func (t Target) String() string {
	if t.Kind == "core" {
		return "core:" + t.Service
	}
	return "plugin:" + t.Plugin + ":" + t.Channel
}

var (
	pluginID    = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	channelName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._/-]{0,63}$`)
	plainToken  = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)
)

func isService(name string) bool {
	switch name {
	case "forward", "inbox", "ports", "sync", "file-transfer":
		return true
	}
	return false
}

func isErrorCode(code string) bool {
	switch code {
	case "invalid_params", "unknown_method", "unsupported", "not_found", "busy", "restricted", "forbidden",
		"terminal_not_allowed", "agent_unavailable", "auth_required", "agent_error", "git_error", "conflict",
		"host_restarted", "window_revoked", "unavailable", "host_offline", "timeout", "internal":
		return true
	}
	return false
}

func isPlugin(id string) bool { return pluginID.MatchString(id) && !strings.Contains(id, "..") }

func isChannel(name string) bool {
	return channelName.MatchString(name) && !strings.Contains(name, "..") && !strings.HasSuffix(name, "/")
}

// message is one of a lane's messages, of which each type uses some fields.
type message struct {
	Type   string     `json:"type"`
	Stream uint32     `json:"stream"`
	Target *Target    `json:"target,omitzero"`
	OK     *bool      `json:"ok,omitzero"`
	Window int        `json:"initWindow,omitzero"`
	Meta   js.Value   `json:"meta,omitzero"`
	Credit int        `json:"addBytes,omitzero"`
	Error  *rpc.Error `json:"error,omitzero"`
}

func (m message) text() []byte {
	text, err := json.Marshal(m, js.Lenient)
	if err != nil {
		panic(err) // Every value in it was JSON before.
	}
	return text
}

// Invalid is why a message was not taken, without anything of what it carries.
type Invalid struct {
	Type    string `json:"type,omitzero"`
	Kind    string `json:"targetKind,omitzero"`
	Service string `json:"service,omitzero"`
	Reason  string `json:"reason"`
	// Answered says that the other side was told.
	Answered bool `json:"repliedAck,omitzero"`

	// stream is the one a lane.open names, 0 when it names none.
	stream uint32
}

func (i Invalid) String() string {
	parts := "type=" + i.Type
	if i.Type == "" {
		parts = "type=<missing>"
	}
	if i.Kind != "" {
		parts += " target=" + i.Kind
	}
	if i.Service != "" {
		parts += " service=" + i.Service
	}
	parts += " reason=" + i.Reason
	if i.Answered {
		parts += " ack=unsupported"
	}
	return parts
}

// unsupported is what the other side is told of a lane.open that is not understood.
func (i Invalid) unsupported() string {
	const update = " Please update Kettu on both client and host."
	named := func(what, name string) string {
		if name != "" && name != redacted {
			return "Unsupported data lane " + what + ` "` + name + `".` + update
		}
		return "Unsupported data lane " + what + "." + update
	}
	switch i.Reason {
	case "unsupported_core_service":
		return named("service", i.Service)
	case "unsupported_target_kind":
		return named("target kind", i.Kind)
	}
	return "Unsupported or invalid lane.open request (" + i.Reason + ")." + update
}

const redacted = "<redacted>"

// plain is a name as it may be logged.
func plain(name string) string {
	if !plainToken.MatchString(name) || strings.Contains(name, "..") {
		return redacted
	}
	return name
}

// parse reads a message, or says why it is none.
func parse(text js.Value) (m message, invalid *Invalid) {
	if !text.IsObject() {
		return m, &Invalid{Reason: "not_object"}
	}
	fields := text.Object()
	kind, ok := fields["type"].String()
	if !ok {
		return m, &Invalid{Reason: "missing_type"}
	}
	m.Type = kind
	wrong := func(reason string) (message, *Invalid) { return m, &Invalid{Type: plain(kind), Reason: reason} }
	switch kind {
	case "lane.open":
		return parseOpen(fields)
	case "lane.ack", "lane.credit", "stream.end", "stream.cancel":
	default:
		return wrong("unknown_type")
	}
	if m.Stream = streamOf(fields["stream"]); m.Stream == 0 {
		return wrong("invalid_stream_id")
	}
	failed := fields["error"]
	switch kind {
	case "lane.ack":
		if !fields["ok"].IsBool() {
			return wrong("invalid_ack_ok")
		}
		taken := fields["ok"].IsTrue()
		m.OK = &taken
		if taken {
			if m.Window = windowOf(fields["initWindow"]); m.Window == 0 {
				return wrong("invalid_init_window")
			}
			if failed.Exists() {
				return wrong("unexpected_ack_error")
			}
			return m, nil
		}
		if fields.Has("initWindow") {
			return wrong("unexpected_ack_window")
		}
	case "lane.credit":
		if m.Credit = windowOf(fields["addBytes"]); m.Credit == 0 {
			return wrong("invalid_credit_bytes")
		}
		return m, nil
	case "stream.end":
		return m, nil
	}
	if failed.Exists() {
		if m.Error = errorOf(failed); m.Error == nil {
			return wrong("invalid_error")
		}
	}
	return m, nil
}

func parseOpen(fields js.Object) (m message, invalid *Invalid) {
	m = message{Type: "lane.open", Stream: streamOf(fields["stream"]), Window: windowOf(fields["initWindow"])}
	given := fields["target"].Object()
	kind, hasKind := given["kind"].String()
	service, hasService := given["service"].String()
	why := &Invalid{Type: m.Type, stream: m.Stream}
	if hasKind {
		why.Kind = plain(kind)
	}
	if kind == "core" && hasService {
		why.Service = plain(service)
	}
	wrong := func(reason string) (message, *Invalid) {
		why.Reason = reason
		return m, why
	}
	if m.Stream == 0 {
		return wrong("invalid_stream_id")
	}
	m.Target = &Target{Kind: kind}
	switch {
	case !hasKind:
		return wrong("invalid_target")
	case kind == "core":
		if !hasService {
			return wrong("invalid_core_service")
		}
		if !isService(service) {
			return wrong("unsupported_core_service")
		}
		m.Target.Service = service
	case kind == "plugin":
		plugin, _ := given["pluginId"].String()
		channel, _ := given["channel"].String()
		if !isPlugin(plugin) || !isChannel(channel) {
			return wrong("invalid_plugin_target")
		}
		m.Target.Plugin, m.Target.Channel = plugin, channel
	default:
		return wrong("unsupported_target_kind")
	}
	if m.Window == 0 {
		return wrong("invalid_init_window")
	}
	if m.Meta = fields["meta"]; m.Meta.Exists() && (!m.Meta.IsObject() || len(m.Meta) > maxMeta) {
		return wrong("invalid_meta")
	}
	return m, nil
}

// streamOf is a stream's id, 0 when the value is none.
func streamOf(value js.Value) uint32 {
	if n, ok := value.Number(); ok && n >= 1 && n <= maxStream && n == float64(uint32(n)) {
		return uint32(n)
	}
	return 0
}

// windowOf is a number of bytes to give credit for, 0 when the value is none.
func windowOf(value js.Value) int {
	if n, ok := value.Number(); ok && n >= 1 && n <= MaxWindow && n == float64(int(n)) {
		return int(n)
	}
	return 0
}

// errorOf takes an error of the other side without what is too long to pass on.
func errorOf(value js.Value) *rpc.Error {
	e := rpc.ErrorOf(value)
	if e == nil || !isErrorCode(e.Code) || units(e.Message) > maxMessage {
		return nil
	}
	if units(e.Log) > maxMessage {
		e.Log = ""
	}
	if len(e.Data) > maxMeta {
		e.Data = nil
	}
	return e
}

// units is the length of a text as JavaScript counts it.
func units(text string) (n int) {
	for _, r := range text {
		n += max(utf16.RuneLen(r), 1)
	}
	return n
}
