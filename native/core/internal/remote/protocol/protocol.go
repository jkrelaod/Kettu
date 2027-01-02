// Package protocol is what a device and its host say on the channel around the host's own protocol:
// the device's hello, the host's welcome, and why a connection ends.
package protocol

import (
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/relay"
)

// The versions a host speaks, and what came with them.
const (
	Oldest    = 1
	Resume    = 2 // A session waits for its device, which says what it received.
	Push      = 2
	Keepalive = 3
	Newest    = 4
)

// Address is where a device may connect to its host without a relay.
type Address struct {
	Host string `json:"host"`
	Port int    `json:"port"`
}

// What a device's hello may name.
const (
	RegionsFeature    = "relay-regions"   // It reads the list of relays.
	StreamFeature     = "response-stream" // It takes long answers as bytes.
	DeviceListFeature = "device-list-watch"
)

// Hello is a device's first message.
type Hello struct {
	Min, Max                int
	Kind, Version, Platform string
	// Data asks for a data lane in place of a session.
	Data bool
	// Name and Model are what a device says of itself while pairing. Without a name it did not.
	Name, Model string
	Features    []string
	// Token names the session the device goes on with, of whose messages it received so many.
	Token    string
	Received int64
	// Standby is "keep" when the connection left behind becomes the session's standby, and "join"
	// when this one does.
	Standby string
	Account string
}

// ReadHello reads a hello; nil when it is not one.
func ReadHello(v js.Value) *Hello {
	o := v.Object()
	versions, client := o.Object("protocol"), o.Object("client")
	from, ok1 := version(versions["min"])
	to, ok2 := version(versions["max"])
	hello := &Hello{Min: from, Max: to}
	fields := true
	for name, field := range map[string]*string{"kind": &hello.Kind, "version": &hello.Version, "platform": &hello.Platform} {
		text, ok := client[name].String()
		*field, fields = text, fields && ok && IsField(text)
	}
	role := o["role"]
	said, _ := role.String()
	hello.Data = said == "data"
	hello.Account, _ = o["account"].String()
	switch {
	case !is(o, "hello"), !ok1, !ok2, from > to, !fields,
		role.Exists() && said != "data" && said != "control",
		o.Has("account") && !IsAccount(hello.Account):
		return nil
	}

	device := o.Object("device")
	model, ok := device["model"].String()
	if name := DeviceName(device["name"]); ok && IsModel(model) {
		hello.Name, hello.Model = name, model
	}
	resume := o.Object("resume")
	token, _ := resume["token"].String()
	received, ok := resume["received"].SafeInteger()
	if ok && received >= 0 && resumeToken.MatchString(token) {
		hello.Token, hello.Received = token, received
		if standby, _ := o["standby"].String(); standby == "keep" || standby == "join" {
			hello.Standby = standby
		}
	}
	features := o["features"].Array()
	for _, feature := range features[:min(len(features), 16)] {
		if name, _ := feature.String(); IsField(name) {
			hello.Features = append(hello.Features, name)
		}
	}
	return hello
}

func is(o js.Object, kind string) bool { said, _ := o["type"].String(); return said == kind }

var resumeToken = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func version(v js.Value) (int, bool) {
	n, ok := v.SafeInteger()
	return int(n), ok && n >= 1
}

// Has tells whether the device named a feature.
func (h *Hello) Has(feature string) bool { return slices.Contains(h.Features, feature) }

// Agreed is the version both sides speak, or why there is none.
func (h *Hello) Agreed() (version int, refused string) {
	switch {
	case h.Max < Oldest:
		return 0, UpdateClient
	case h.Min > Newest:
		return 0, UpdateHost
	}
	return min(h.Max, Newest), ""
}

// ReadPromote reads how many messages a device received that takes its session over on this
// connection; ok is false for any other message.
func ReadPromote(v js.Value) (received int64, ok bool) {
	o := v.Object()
	received, ok = o["received"].SafeInteger()
	return received, ok && received >= 0 && is(o, "standby.promote")
}

// Why a host ends a connection.
const (
	UpdateClient = "update_client" // The device speaks only older versions.
	UpdateHost   = "update_host"   // The device speaks only newer versions.
	Invalid      = "invalid"       // The device broke the protocol.
	Removed      = "removed"       // The owner removed the device.
	Rejected     = "rejected"      // The owner did not add the device.
	RemoteOff    = "remote_off"
	Stopping     = "stopping"
	Unavailable  = "unavailable" // The host runs no sessions now; try again.
	Busy         = "busy"        // Another device is asked about.
	CoolingDown  = "cooling_down"
	OtherAccount = "other_account"
)

// Closing is a connection's last message.
type Closing struct {
	Type   string `json:"type"`
	Reason string `json:"reason"`
}

// Close is the message that ends a connection for this reason.
func Close(reason string) Closing { return Closing{"closing", reason} }

// Welcome answers a hello.
type Welcome struct {
	Type      string       `json:"type"`
	Protocol  int          `json:"protocol"`
	Host      Host         `json:"host"`
	Features  []string     `json:"features"`
	Role      string       `json:"role"`
	Device    Named        `json:"device"`
	Terminal  bool         `json:"terminal"`
	Addresses []Address    `json:"addresses"`
	Relay     *relay.Place `json:"relay,omitzero"`
	// Resume is the token the device goes on with.
	Resume  string   `json:"resume,omitzero"`
	Resumed *Resumed `json:"resumed,omitzero"`
	Account string   `json:"account,omitzero"`
	// ClientID is the host's sign-in at the account service.
	ClientID string   `json:"clientId,omitzero"`
	Daemon   js.Value `json:"daemon,omitzero"`
}

// Host is what a host says of itself.
type Host struct {
	Name       string `json:"name"`
	Platform   string `json:"platform"`
	Version    string `json:"version"`
	SystemName string `json:"systemName,omitzero"`
	// DeviceID is what this computer is called where it is a device itself.
	DeviceID string `json:"deviceId,omitzero"`
}

// Named is a device as its host calls it.
type Named struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Resumed names the last request of the device that arrived.
type Resumed struct {
	Request int64 `json:"request"`
}

const (
	maxField = 64
	maxName  = 64
)

// IsField tells whether text may be a device's kind, platform or version, or a feature.
func IsField(text string) bool { return text != "" && js.Len(text) <= maxField }

// IsModel tells whether text may be a device's model, which it may leave out.
func IsModel(text string) bool {
	return js.Len(text) <= maxField && !strings.ContainsFunc(text, func(r rune) bool { return r < ' ' })
}

// IsAccount tells whether text may be the id of an account.
func IsAccount(text string) bool {
	return text != "" && js.Len(text) <= 128 && !strings.ContainsFunc(text, unicode.IsControl)
}

// IsName tells whether text is a device's name as the host keeps it.
func IsName(text string) bool {
	return text != "" && js.Trim(text) == text && utf8.RuneCountInString(text) <= maxName &&
		!strings.ContainsFunc(text, func(r rune) bool { return r < ' ' })
}

// DeviceName makes what someone typed a name the host keeps; "" when nothing is left.
func DeviceName(v js.Value) string {
	typed, _ := v.String()
	if js.Len(typed) > 1024 { // Refused rather than cut, so that no device has megabytes looked through.
		return ""
	}
	name := js.Trim(strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f {
			return -1
		}
		return r
	}, typed))
	if runes := []rune(name); len(runes) > maxName {
		name = js.Trim(string(runes[:maxName]))
	}
	return name
}
