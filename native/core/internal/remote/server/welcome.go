package server

import (
	"regexp"
	"slices"
	"time"

	"github.com/kettuai/kettu/native/core/internal/remote/devices"
	"github.com/kettuai/kettu/native/core/internal/remote/protocol"
)

// features are what every host of this version can do, each as its first app called it.
var features = []string{
	"bytes", "load", "patch-image-refs", "tool-output-append", "structured-diff", "session-list-delta",
	"archived-sessions-lazy", protocol.DeviceListFeature, "session-scope", "session-authorized-root",
	"session-existing-worktree", "manual-unread", protocol.StreamFeature, laneFeature, "file-transfer", "host-fs",
}

const laneFeature = "data-lane"

var clientID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// welcome says what the session can do now, and gives it a new name to go on with; mu is held.
func (s *session) welcome(c *connection, resumed *protocol.Resumed) protocol.Welcome {
	server := s.server
	facts := server.Facts()
	if s.version >= protocol.Resume {
		s.token = server.token(s, s.token)
	}
	offered := server.Regions != nil && server.Regions.Offered()
	s.readsList = offered && c.hello.Has(protocol.RegionsFeature)
	s.streams.Store(c.hello.Has(protocol.StreamFeature))
	can := slices.Clone(features)
	add := func(is bool, names ...string) {
		if is {
			can = append(can, names...)
		}
	}
	add(s.version >= protocol.Push && server.Notifications != nil, "push", "web-push")
	add(offered, protocol.RegionsFeature)
	add(s.version >= protocol.Keepalive, "standby")
	add(facts.ReverseHosts, "reverse-host")
	add(facts.Daemon.Exists(), "account-attach")
	welcome := protocol.Welcome{
		Type: "welcome", Protocol: s.version, Host: facts.Host, Features: can, Role: "owner",
		Device: protocol.Named{ID: s.device, Name: s.name}, Terminal: facts.Terminal,
		Addresses: addresses(facts.Addresses), Relay: facts.Relay, Resume: s.token, Resumed: resumed,
		Account: facts.Account, Daemon: facts.Daemon,
	}
	if facts.Account != "" && clientID.MatchString(facts.Client) {
		welcome.ClientID = facts.Client
	}
	return welcome
}

// addresses is a list even when there are none.
func addresses(list []protocol.Address) []protocol.Address {
	if list == nil {
		return []protocol.Address{}
	}
	return list
}

// PortDevice tells the other hosts of this computer whom a port serves, and what of their answers the
// device can read.
type PortDevice struct {
	ID               string `json:"id"`
	Name             string `json:"name"`
	Kind             string `json:"kind,omitzero"`
	Browser          bool   `json:"browser,omitzero"`
	ImageRefs        bool   `json:"imageRefs,omitzero"`
	PatchImageRefs   bool   `json:"patchImageRefs,omitzero"`
	ToolDigests      bool   `json:"toolDigests,omitzero"`
	ToolOutputAppend bool   `json:"toolOutputAppend,omitzero"`
	StructuredDiff   bool   `json:"structuredDiff,omitzero"`
	PluginPages      bool   `json:"pluginPages,omitzero"`
	PluginFrames     bool   `json:"pluginFrames,omitzero"`
	PluginAgents     bool   `json:"pluginAgents,omitzero"`
	DeviceListWatch  bool   `json:"deviceListWatch,omitzero"`
}

func portDevice(device devices.Device, hello *protocol.Hello) PortDevice {
	return PortDevice{
		ID: device.ID, Name: device.Name, Kind: device.Kind,
		Browser:          hello.Has("browser"),
		ImageRefs:        hello.Has("image-refs"),
		PatchImageRefs:   hello.Has("patch-image-refs"),
		ToolDigests:      hello.Has("tool-digests"),
		ToolOutputAppend: hello.Has("tool-output-append"),
		StructuredDiff:   hello.Has("structured-diff"),
		PluginPages:      hello.Has("plugin-pages"),
		PluginFrames:     hello.Has("plugin-frames"),
		PluginAgents:     hello.Has("plugin-agents"),
	}
}

// timesEvery is how often a device hears of new round trips when nothing else changed.
const timesEvery = time.Minute

// telling is what a device last heard of something that is told again when it changes.
type telling struct {
	what, times string
	at          time.Time
	told        bool
	later       *time.Timer
}

// again forgets what was told, as after a welcome.
func (t *telling) again() { t.told = false }

// due tells whether to say it now. When only the times changed, that is once a minute, and later is
// called then.
func (t *telling) due(now Told, later func()) bool {
	if now.What == "" && !t.told || !now.Message.Exists() {
		return false
	}
	if t.told && t.what == now.What {
		if t.times == now.Times || t.later != nil {
			return false
		}
		if wait := time.Until(t.at.Add(timesEvery)); wait > 0 {
			t.later = time.AfterFunc(wait, later)
			return false
		}
	}
	t.stop()
	t.what, t.times, t.at, t.told = now.What, now.Times, time.Now(), now.What != ""
	return true
}

func (t *telling) stop() {
	if t.later != nil {
		t.later.Stop()
		t.later = nil
	}
}

// tellRegions tells the device of the relays when there is something new.
func (s *session) tellRegions() {
	regions := s.server.Regions
	if regions == nil {
		return
	}
	tell := func(t *telling, now Told) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.stage != open {
			return
		}
		if t.due(now, func() {
			s.mu.Lock()
			t.later = nil
			s.mu.Unlock()
			s.tellRegions()
		}) {
			s.send(now.Message)
		}
	}
	tell(&s.own, regions.Own())
	s.mu.Lock()
	reads := s.readsList
	s.mu.Unlock()
	if reads {
		tell(&s.list, regions.List())
	}
}

// shownBy lists what the connected sessions of a device show.
func (s *Server) shownBy(device string) (shown []string) {
	for _, session := range s.of(device) {
		for _, id := range session.showsNow() {
			if !slices.Contains(shown, id) {
				shown = append(shown, id)
			}
		}
	}
	return shown
}

func (s *Server) notInFront() {
	if s.Notifications != nil {
		s.Notifications.Changed()
	}
}
