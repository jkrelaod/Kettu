// Package server is the host's side of every device that connects to it. A connection begins with a
// handshake, which a paired device, one with the open pairing code, or one of the same account can
// make. Its hello opens a session, which is the device's way to the agent host: requests, answers and
// events pass through it as they are written, but for what only this side may see or has to do. A
// session outlives its connection for a while, and the device's next one takes it over.
package server

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/devices"
	"github.com/kettuai/kettu/native/core/internal/remote/pairing"
	"github.com/kettuai/kettu/native/core/internal/remote/port"
	"github.com/kettuai/kettu/native/core/internal/remote/protocol"
	"github.com/kettuai/kettu/native/core/internal/remote/relay"
	"github.com/kettuai/kettu/native/core/internal/remote/rpc"
	"github.com/kettuai/kettu/native/core/internal/remote/state"
	"github.com/kettuai/kettu/native/core/internal/remote/texts"
	"github.com/kettuai/kettu/native/core/internal/remote/uploads"
)

const (
	// unseenFor is how long a device may stay away before it is removed, which is looked for every
	// sweepEvery.
	unseenFor  = 90 * 24 * time.Hour
	sweepEvery = time.Hour
	// probeEvery is how often the way to each device is timed.
	probeEvery = time.Minute
	// reportEvery is how often what changes all the time is reported at most.
	reportEvery = time.Second

	mostHostName = 256
)

// Options are what the server works with.
type Options struct {
	Key      *ecdh.PrivateKey
	Devices  *devices.Store
	Activity *devices.Activity
	Codes    *pairing.Codes
	// Requests are those of devices of the same account.
	Requests *pairing.Requests
	Uploads  *uploads.Folder
	Texts    *texts.Texts
	Ports    Ports
	Methods  Methods
	// Notifications and Regions are nil where the host has none.
	Notifications Notifications
	Regions       Regions
	// Services serve the streams that devices open on data lanes, each in a goroutine of its own. They
	// have the names of what the streams are for, such as core:inbox.
	Services map[string]func(*LaneRequest)
	// Admin passes on a request that the app itself answers. The params are good until it returns; the
	// answer may come later, from any goroutine.
	Admin func(device, method string, params js.Value, answer func(result js.Value, failed *rpc.Error))
	// Joined hears of each device that was not paired before: by a code, or "account".
	Joined func(device devices.Device, via string)
	// Changed is called when Reports, Online or Refused give something else. It may not block.
	Changed func()
	Log     state.Log
	// Delivered logs how long something took to reach a device.
	Delivered func(level, text string, fields any)

	Times Times
}

// Ports connect a device with the other hosts of this computer. Each tells its host whom the port
// serves. An error is for a host that does not run now.
type Ports interface {
	Agent(ctx context.Context, device PortDevice) (*port.Port, error)
	Terminals(ctx context.Context, device PortDevice) (*port.Port, error)
	Phones(ctx context.Context, device PortDevice) (*port.Port, error)
	// Desktop is for this computer's screen; via is direct, p2p or relay.
	Desktop(ctx context.Context, device PortDevice, via string) (*port.Port, error)
}

// Methods names the requests that others than the agent host answer, and those of them that matter
// here.
type Methods struct {
	// Admin are the app's own, and Phones those of the host of phones and simulators.
	Admin, Phones []string
	// Desktop are those of this computer's screen, and DesktopHere those of them only for this
	// computer's own user.
	Desktop, DesktopHere []string
	// Reads are the last parts of the methods that change nothing, which are logged only when slow.
	Reads []string
}

// Notifications are what a host sends a device that is not connected.
type Notifications interface {
	// Get is what the device set, and Set changes it.
	Get(device string) js.Value
	Set(device string, params js.Value) (js.Value, *rpc.Error)
	// Forget is for a device that was removed.
	Forget(device string)
	// Changed is called when a device is not in front any more, or shows something else.
	Changed()
}

// Regions are the relays a device may choose from.
type Regions interface {
	// Offered tells whether welcomes name the list.
	Offered() bool
	// List is for the devices that read it, and Own, of the owner's relays, for all.
	List() Told
	Own() Told
	// Prefers takes the choice of a device, and Seen is told of each that connects.
	Prefers(device string, message js.Value)
	Seen(device string)
}

// Told is a message that is sent again when it changes. When only its times did, that can wait.
type Told struct {
	Message js.Value
	// What is all but the times, and empty while there is nothing to say.
	What, Times string
}

// Times are how long things take, which tests shorten.
type Times struct {
	// Hello is how long a connection has until its hello, and Hold how long a device is turned away
	// that the owner disconnected.
	Hello, Hold time.Duration
	// Away is how long a session waits for its device, and AwayBehind for one in the background.
	Away, AwayBehind time.Duration
	// Quiet is how long a device says nothing before it is asked, and Silent how long it then has.
	Quiet, Silent time.Duration
	// LaneIdle is how long a data lane stays open without a stream.
	LaneIdle time.Duration
}

var usual = Times{
	Hello: 10 * time.Second, Hold: 30 * time.Second,
	Away: time.Minute, AwayBehind: 5 * time.Minute,
	Quiet: 15 * time.Second, Silent: 5 * time.Second,
	LaneIdle: time.Minute,
}

// Facts is what welcomes say of the host.
type Facts struct {
	Host      protocol.Host
	Addresses []protocol.Address
	// Terminal tells whether devices may use the terminal.
	Terminal bool
	// Relay is where the host is found while it uses relays, and RelayID its name there.
	Relay   *relay.Place
	RelayID string
	// Account and Client are those the host is signed in with, empty while it is not.
	Account, Client string
	// ReverseHosts tells whether the host can connect back to a device.
	ReverseHosts bool
	// Daemon is what a host without a window says of itself.
	Daemon js.Value
}

// Server is the host's side of all connections.
type Server struct {
	Options
	admin, phones, desktop, desktopHere, reads map[string]bool

	ctx  context.Context
	stop context.CancelFunc

	// mu is never held while anything else of this package is called.
	mu          sync.Mutex
	facts       Facts
	connections map[*connection]bool
	sessions    map[*session]bool
	lanes       map[*dataLane]bool
	frames      frames
	// tokens name the sessions that a hello can go on with.
	tokens map[string]*session
	// focused is what each device showed last, which outlives its sessions.
	focused map[string][]string
	held    map[string]time.Time
	refused int
	// reported is when Changed was last called for what changes all the time, and reporting whether it
	// will be.
	reported  time.Time
	reporting bool
}

// New is a server that has no connections yet.
func New(options Options, facts Facts) *Server {
	s := &Server{Options: options, facts: facts,
		admin: set(options.Methods.Admin), phones: set(options.Methods.Phones), reads: set(options.Methods.Reads),
		desktop: set(options.Methods.Desktop), desktopHere: set(options.Methods.DesktopHere),
		connections: map[*connection]bool{}, sessions: map[*session]bool{}, lanes: map[*dataLane]bool{},
		tokens: map[string]*session{}, focused: map[string][]string{}, held: map[string]time.Time{}}
	for _, time := range []struct{ given, usual *time.Duration }{
		{&s.Times.Hello, &usual.Hello}, {&s.Times.Hold, &usual.Hold}, {&s.Times.Away, &usual.Away},
		{&s.Times.AwayBehind, &usual.AwayBehind}, {&s.Times.Quiet, &usual.Quiet}, {&s.Times.Silent, &usual.Silent},
		{&s.Times.LaneIdle, &usual.LaneIdle},
	} {
		if *time.given == 0 {
			*time.given = *time.usual
		}
	}
	s.ctx, s.stop = context.WithCancel(context.Background())
	return s
}

func set(names []string) map[string]bool {
	s := make(map[string]bool, len(names))
	for _, name := range names {
		s[name] = true
	}
	return s
}

// Watch removes devices that were not seen for long and times the way to the others, until the server
// stops.
func (s *Server) Watch() {
	sweep, probe := time.NewTicker(sweepEvery), time.NewTicker(probeEvery)
	defer sweep.Stop()
	defer probe.Stop()
	s.sweep()
	for {
		select {
		case <-sweep.C:
			s.sweep()
		case <-probe.C:
			s.Probe()
		case <-s.ctx.Done():
			return
		}
	}
}

func (s *Server) sweep() {
	now := time.Now()
	for _, device := range s.Devices.List() {
		seen := device.AddedAt
		if device.LastConnectedAt != nil {
			seen = *device.LastConnectedAt
		}
		if now.Sub(time.UnixMilli(seen)) >= unseenFor && len(s.of(device.ID)) == 0 {
			s.RemoveDevice(device.ID, "unseen")
		}
	}
}

// Probe times the way to every connected device.
func (s *Server) Probe() {
	for _, session := range s.of("") {
		session.probe()
	}
}

// Facts is what welcomes say now.
func (s *Server) Facts() Facts {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.facts
}

// of lists the sessions of a device, or all without one.
func (s *Server) of(device string) (found []*session) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for session := range s.sessions {
		if device == "" || session.device == device {
			found = append(found, session)
		}
	}
	return found
}

// change changes the facts, and tells whether that made a difference.
func (s *Server) change(change func(*Facts)) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	before := s.facts
	change(&s.facts)
	return !reflect.DeepEqual(before, s.facts)
}

// tell sends every session a message, all of the same kind.
func (s *Server) tell(message any) {
	text := js.Value(js.Stringify(message))
	for _, session := range s.of("") {
		session.send(text)
	}
}

// SetAddresses is where devices may connect without a relay.
func (s *Server) SetAddresses(addresses []protocol.Address) {
	if s.change(func(f *Facts) { f.Addresses = addresses }) {
		s.tell(struct {
			Type      string             `json:"type"`
			Addresses []protocol.Address `json:"addresses"`
		}{"addresses", addresses})
	}
}

// SetTerminal allows devices the terminal, or takes it from them with those they have open.
func (s *Server) SetTerminal(allowed bool) {
	if !s.change(func(f *Facts) { f.Terminal = allowed }) {
		return
	}
	s.tell(struct {
		Type    string `json:"type"`
		Allowed bool   `json:"allowed"`
	}{"terminal", allowed})
	if !allowed {
		for _, session := range s.of("") {
			session.terminals.close(s.Texts.Error("terminal_not_allowed", "terminal.notAllowed"))
		}
	}
}

// SetHostName gives the host another name.
func (s *Server) SetHostName(name string) {
	if name != "" && js.Len(name) <= mostHostName && s.change(func(f *Facts) { f.Host.Name = name }) {
		s.tell(struct {
			Type string `json:"type"`
			Name string `json:"name"`
		}{"host.renamed", name})
	}
}

// SetRelay is called before the host goes to other relays, or to none. It returns once the devices
// that came over a relay have all that was sent, or cannot get it any more.
func (s *Server) SetRelay(ctx context.Context, place *relay.Place) {
	s.change(func(f *Facts) { f.Relay = place })
	s.tell(struct {
		Type  string       `json:"type"`
		Relay *relay.Place `json:"relay"`
	}{"relay", place})
	var left sync.WaitGroup
	for _, session := range s.of("") {
		if c := session.connection(); c != nil && c.origin.relayed() {
			left.Go(func() { session.outbox.Flush(ctx) })
		}
	}
	left.Wait()
}

// SetAccount is called when the host signs in or out. Devices of another account have to go.
func (s *Server) SetAccount(account, client string) {
	s.change(func(f *Facts) { f.Account, f.Client = account, client })
	if account == "" {
		return
	}
	s.each(func(device string) bool {
		d, ok := s.Devices.Get(device)
		return ok && d.Account != nil && *d.Account != account
	}, protocol.OtherAccount)
}

// SetDaemon changes what a host without a window says of itself.
func (s *Server) SetDaemon(daemon js.Value) { s.change(func(f *Facts) { f.Daemon = daemon }) }

// RegionsChanged is called when Regions gives something else.
func (s *Server) RegionsChanged() {
	for _, session := range s.of("") {
		session.tellRegions()
	}
}

// Event sends something of the host itself to the device that it is for, or to all without one, and
// not to `except`.
func (s *Server) Event(event js.Value, device, except string) {
	text := slices.Concat(js.Value(`{"type":"event","event":`), event, js.Value("}"))
	for _, session := range s.of(device) {
		if session.device != except {
			session.send(text)
		}
	}
}

// Say sends a message to all sessions of a device.
func (s *Server) Say(device string, message js.Value) {
	for _, session := range s.of(device) {
		session.send(message)
	}
}

// Flush returns once every device has what was sent, or cannot get it now.
func (s *Server) Flush(ctx context.Context) {
	var left sync.WaitGroup
	for _, session := range s.of("") {
		left.Go(func() { session.outbox.Flush(ctx) })
	}
	left.Wait()
}

// closer is anything that a device has open here.
type closer interface{ close(reason string) }

// each ends all that the devices have open for which `which` is true, and returns once they were told
// why. It is called with "" for a connection whose device is not known yet.
func (s *Server) each(which func(device string) bool, reason string) {
	var open []closer
	s.mu.Lock()
	for c := range s.connections {
		if which(c.deviceID()) {
			open = append(open, c)
		}
	}
	for session := range s.sessions {
		if which(session.device) {
			open = append(open, session)
		}
	}
	for lane := range s.lanes {
		if which(lane.device.ID) {
			open = append(open, lane)
		}
	}
	s.mu.Unlock()
	var left sync.WaitGroup
	for _, one := range open {
		left.Go(func() { one.close(reason) })
	}
	left.Wait()
}

// AddDevice pairs a device: with "code", "account", "ssh" or "reverse". With allow, that is asked in the
// step in which it is kept.
func (s *Server) AddDevice(device devices.Device, via string, allow func() bool) (added devices.Device, ok bool) {
	_, known := s.Devices.WithKey(device.Key())
	added, ok = s.Devices.Add(device, allow)
	if !ok {
		return added, false
	}
	s.mu.Lock()
	delete(s.held, added.ID)
	s.mu.Unlock()
	event := devices.Event{Kind: devices.Paired}
	if via != "code" {
		event.Via = via
	}
	s.Activity.Note(added.ID, event)
	for _, session := range s.of(added.ID) {
		session.rename(added.Name)
	}
	s.Changed()
	// One set up again, as an update over SSH does, is no news.
	if !known && s.Joined != nil {
		s.Joined(added, via)
	}
	return added, true
}

// RemoveDevice forgets a device and ends all it has open: by "owner", "unseen" or "reset".
func (s *Server) RemoveDevice(id, by string) bool {
	// Forgotten first, so that a handshake meanwhile finds it removed.
	if !s.Devices.Remove(id) {
		return false
	}
	s.each(func(device string) bool { return device == id }, protocol.Removed)
	s.mu.Lock()
	delete(s.held, id)
	delete(s.focused, id)
	s.mu.Unlock()
	if s.Notifications != nil {
		s.Notifications.Forget(id)
	}
	s.Activity.Note(id, devices.Event{Kind: devices.WasRemoved, By: by})
	s.Changed()
	return true
}

// DisconnectDevice ends all a device has open and turns it away for a moment, as an app in front would
// be back within a second. It stays paired.
func (s *Server) DisconnectDevice(id string) bool {
	if _, ok := s.Devices.Get(id); !ok {
		return false
	}
	s.mu.Lock()
	s.held[id] = time.Now().Add(s.Times.Hold)
	s.mu.Unlock()
	// Apps of every version take this reason for a host to try again.
	s.each(func(device string) bool { return device == id }, protocol.Unavailable)
	s.Changed()
	return true
}

func (s *Server) holds(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	until, held := s.held[id]
	if held && !time.Now().Before(until) {
		delete(s.held, id)
		return false
	}
	return held
}

// RenameDevice gives a device the name that someone typed, and tells whether it is one: "owner" or
// "device" did.
func (s *Server) RenameDevice(id string, name js.Value, by string) (renamed devices.Device, ok bool) {
	kept := protocol.DeviceName(name)
	before, ok := s.Devices.Get(id)
	if kept == "" || !ok {
		return devices.Device{}, false
	}
	if kept == before.Name {
		return before, true
	}
	if !s.Devices.Rename(id, kept) {
		return devices.Device{}, false
	}
	s.Activity.Note(id, devices.Event{Kind: devices.Renamed, From: before.Name, To: kept, By: by})
	for _, session := range s.of(id) {
		session.rename(kept)
	}
	s.Changed()
	before.Name = kept
	return before, true
}

// Reset removes every device and voids the code, for a host that gets a new identity.
func (s *Server) Reset() {
	s.Codes.Stop()
	s.Requests.Stop()
	for _, device := range s.Devices.List() {
		s.RemoveDevice(device.ID, "reset")
	}
	s.Devices.ForgetRemoved()
	s.Activity.Flush()
}

// Stop tells every device why and ends all connections.
func (s *Server) Stop(reason string) {
	s.stop()
	s.Codes.Stop()
	s.Requests.Stop()
	s.each(func(string) bool { return true }, reason)
	s.Devices.Flush()
	s.Activity.Flush()
}

// Report is a device's session as its owner sees it.
type Report struct {
	Device string `json:"device"`
	Path
	// Address is the device's, only on the host's own networks.
	Address string `json:"address,omitzero"`
	// RTT is the last round trip in milliseconds.
	RTT      *int64 `json:"rtt"`
	Since    int64  `json:"since"`
	BytesIn  int64  `json:"bytesIn"`
	BytesOut int64  `json:"bytesOut"`
	Standby  *Path  `json:"standby,omitzero"`
}

// Reports has one for each connected device, of its newest session.
func (s *Server) Reports() []Report {
	newest := map[string]Report{}
	for _, session := range s.of("") {
		if report, ok := session.report(); ok && report.Since >= newest[report.Device].Since {
			newest[report.Device] = report
		}
	}
	reports := make([]Report, 0, len(newest))
	for _, report := range newest {
		reports = append(reports, report)
	}
	slices.SortFunc(reports, func(a, b Report) int { return js.Compare(a.Device, b.Device) })
	return reports
}

// Online lists the connected devices.
func (s *Server) Online() []string {
	ids := []string{}
	for _, report := range s.Reports() {
		ids = append(ids, report.Device)
	}
	return ids
}

// Lanes counts the connections for data that a device has, or all without one.
func (s *Server) Lanes(device string) (count int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for lane := range s.lanes {
		if device == "" || lane.device.ID == device {
			count++
		}
	}
	return count
}

// Refused is how many connections were turned away at their first message, or before it.
func (s *Server) Refused() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.refused
}

// Refuse counts a connection that was turned away.
func (s *Server) Refuse() {
	s.mu.Lock()
	s.refused++
	s.mu.Unlock()
	s.report()
}

// report calls Changed, at once or a moment later, for what may change many times a second.
func (s *Server) report() {
	s.mu.Lock()
	wait := time.Until(s.reported.Add(reportEvery))
	if s.reporting || s.ctx.Err() != nil {
		s.mu.Unlock()
		return
	}
	now := wait <= 0
	if s.reporting = !now; now {
		s.reported = time.Now()
	}
	s.mu.Unlock()
	if now {
		s.Changed()
		return
	}
	time.AfterFunc(wait, func() {
		s.mu.Lock()
		s.reporting, s.reported = false, time.Now()
		s.mu.Unlock()
		if s.ctx.Err() == nil {
			s.Changed()
		}
	})
}

// Showing tells whether a connected device has the session in front now.
func (s *Server) Showing(device, id string) bool {
	return slices.ContainsFunc(s.of(device), func(session *session) bool { return session.showing(id) })
}

// Foreground tells whether a device is connected and in front of someone.
func (s *Server) Foreground(device string) bool {
	return slices.ContainsFunc(s.of(device), (*session).foreground)
}

// Focused lists the sessions a device showed last, also while it is away.
func (s *Server) Focused(device string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.focused[device]
}

func (s *Server) focus(device string, sessions []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.focused[device] = sessions; len(sessions) == 0 {
		delete(s.focused, device)
	}
}

// token names a session for its device's next hello, in place of the name it had.
func (s *Server) token(session *session, before string) string {
	random := make([]byte, 32)
	rand.Read(random)
	token := base64.RawURLEncoding.EncodeToString(random)
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.tokens, before)
	s.tokens[token] = session
	return token
}

// named is the session a device goes on with. Unless it only joins it, the name is spent.
func (s *Server) named(token, device string, spend bool) *session {
	s.mu.Lock()
	defer s.mu.Unlock()
	session := s.tokens[token]
	if spend {
		delete(s.tokens, token)
	}
	if session == nil || session.device != device {
		return nil
	}
	return session
}

// began keeps a session that opened, unless the server stopped meanwhile.
func (s *Server) began(c *connection, session *session) bool {
	s.mu.Lock()
	if s.ctx.Err() != nil {
		s.mu.Unlock()
		return false
	}
	delete(s.connections, c)
	s.sessions[session] = true
	s.mu.Unlock()
	s.Devices.Connected(session.device)
	s.Activity.Opened(session.device)
	s.Changed()
	return true
}

func (s *Server) ended(session *session, token string) {
	s.mu.Lock()
	delete(s.sessions, session)
	delete(s.tokens, token)
	s.mu.Unlock()
	s.frames.close(session, "")
	// A device that was connected for months is not one unseen for as long.
	s.Devices.Connected(session.device)
	s.Activity.Ended(session.device)
	s.Changed()
}
