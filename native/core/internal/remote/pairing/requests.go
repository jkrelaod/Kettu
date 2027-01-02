package pairing

import (
	"crypto/sha256"
	"crypto/subtle"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/relay"
)

const (
	// askFor is how long the owner and the user of the device have to answer.
	askFor = 2 * time.Minute
	// After strikes requests in a row that came to nothing, none is taken for restFor.
	strikes = 3
	restFor = 10 * time.Minute

	nonceBytes = sha256.Size
)

// Why a request ended.
const (
	wasAdded  = "added"
	Rejected  = "rejected"
	Cancelled = "cancelled"
	Expired   = "expired"
	Stopped   = "stopped"
)

// Transcript is what both sides of an exchange have that the digits are made of.
type Transcript struct {
	Hash        string `json:"hash"`
	HostNonce   string `json:"hostNonce"`
	DeviceNonce string `json:"deviceNonce"`
}

// Group is several computers a device asks at once, by their ids on the relay.
type Group struct {
	ID    string   `json:"id"`
	Hosts []string `json:"hosts"`
}

// Approver is the paired device on which the owner answered.
type Approver struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Progress is how a request is doing, for every window of the owner.
type Progress struct {
	RequestID int64 `json:"requestId"`
	// Request is the question, or why it is over.
	Request any `json:"request"`
}

type question struct {
	State     string `json:"state"`
	Device    Asking `json:"device"`
	Code      string `json:"code"`
	StartedAt int64  `json:"startedAt"`
	ExpiresAt int64  `json:"expiresAt"`
	// RemainingMs is for a reader whose clock is not this one.
	RemainingMs     int64      `json:"remainingMs"`
	DeviceConfirmed bool       `json:"deviceConfirmed"`
	Approved        bool       `json:"approved,omitzero"`
	Transcript      Transcript `json:"transcript"`
	Group           *Group     `json:"group,omitzero"`
}

type over struct {
	State      string `json:"state"`
	Reason     string `json:"reason"`
	AnsweredOn string `json:"answeredOn,omitzero"`
}

// Outcome is what both sides said: to add the device under this name, or why not.
type Outcome struct{ Name, Reason string }

// Requests takes requests of devices of the same account to be added, one at a time. The first
// answer counts. A device is added only once the owner said so and its user that the digits match.
type Requests struct {
	// Send tells the owner's windows of the progress of a request. It is called in order, and may
	// not block or call back.
	Send func(Progress)

	mu      sync.Mutex
	on      bool
	strikes int
	rest    time.Time
	request *Request
	last    int64
}

// Request is the hold of one connection on the one request there can be.
type Request struct {
	// id is set once the owner is asked.
	id        int64
	question  question
	expires   time.Time
	timer     *time.Timer
	approved  bool
	name      string
	by        *Approver
	confirmed bool
	outcome   chan Outcome
	// ended is why the request is over.
	ended string
}

// SetOn has the host take requests, or none, which ends an open one.
func (r *Requests) SetOn(on bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.on = on; !on {
		r.end(r.request, Stopped, nil)
	}
}

// Stop ends an open request, as when remote access does.
func (r *Requests) Stop() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.end(r.request, Stopped, nil)
}

// On tells whether the host takes requests.
func (r *Requests) On() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.on
}

// Pending is the question the owner has to answer now, for a window that opens later, or nil.
func (r *Requests) Pending() *Progress {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.request == nil || r.request.id == 0 || r.request.approved {
		return nil
	}
	progress := r.request.progress()
	return &progress
}

// Claim holds the request for a connection, or tells why not: busy or cooling_down. Whoever has it
// must Release it.
func (r *Requests) Claim() (request *Request, refused string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if wallClock().Before(r.rest) {
		return nil, "cooling_down"
	}
	if r.request != nil {
		return nil, "busy"
	}
	r.request = &Request{outcome: make(chan Outcome, 1)}
	return r.request, ""
}

// Ask asks the owner about the device. The outcome comes on the channel once both sides said yes, or
// the request ended.
func (r *Requests) Ask(request *Request, device Asking, digits string, transcript Transcript, group *Group) <-chan Outcome {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.request != request || request.id != 0 {
		ended := make(chan Outcome, 1)
		ended <- Outcome{Reason: Stopped}
		return ended
	}
	r.last++
	request.id = r.last
	now := wallClock()
	request.expires = now.Add(askFor)
	request.timer = time.AfterFunc(askFor, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.end(request, Expired, nil)
	})
	request.question = question{State: "confirm", Device: device, Code: digits, StartedAt: now.UnixMilli(),
		ExpiresAt: request.expires.UnixMilli(), Transcript: transcript, Group: group}
	r.Send(request.progress())
	return request.outcome
}

// Answer is the owner's, given on this computer or on the paired device it names. It tells whether it
// counted. Whoever said yes may take that back until the device is kept, and give another name until
// its user confirmed.
func (r *Requests) Answer(id int64, add bool, name string, by *Approver) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	request := r.request
	if request == nil || request.id == 0 || request.id != id || !r.inTime(request) {
		return false
	}
	if request.approved && (by == nil) != (request.by == nil) || request.approved && by != nil && by.ID != request.by.ID {
		return false
	}
	if !add {
		r.end(request, Rejected, by)
		return true
	}
	if request.approved && request.confirmed {
		return false
	}
	before := request.approved
	request.approved, request.name, request.by = true, name, by
	if !before {
		r.decide(request)
	}
	return true
}

// Confirm is for a device whose user said that the digits match.
func (r *Requests) Confirm(request *Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.request != request || request.id == 0 || request.confirmed || !r.inTime(request) {
		return
	}
	request.confirmed = true
	r.Send(request.progress())
	r.decide(request)
}

func (r *Requests) decide(request *Request) {
	if request.approved && request.confirmed {
		request.outcome <- Outcome{Name: request.name}
	}
}

// Keep is asked in the step in which the device is kept. After a no, nothing of it may be, and
// Ended tells why.
func (r *Requests) Keep(request *Request) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.request != request || !request.approved || !request.confirmed || !r.inTime(request) {
		return false
	}
	r.strikes = 0
	r.close(request, wasAdded, request.by)
	return true
}

// Ended is why a request is over; empty while it is not.
func (r *Requests) Ended(request *Request) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return request.ended
}

// Release is for a connection that is over. A request the owner was never asked about goes without a
// word.
func (r *Requests) Release(request *Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.request == request && request.id == 0 {
		r.request = nil
		return
	}
	r.end(request, Cancelled, nil)
}

// inTime ends a request whose time ran out while the computer slept.
func (r *Requests) inTime(request *Request) bool {
	if wallClock().Before(request.expires) {
		return true
	}
	r.end(request, Expired, nil)
	return false
}

func (r *Requests) end(request *Request, reason string, by *Approver) {
	if request == nil || r.request != request {
		return
	}
	if reason != Stopped {
		if r.strikes++; r.strikes >= strikes {
			r.strikes, r.rest = 0, wallClock().Add(restFor)
		}
	}
	decided := request.approved && request.confirmed
	r.close(request, reason, by)
	if !decided {
		request.outcome <- Outcome{Reason: reason}
	}
}

func (r *Requests) close(request *Request, reason string, by *Approver) {
	r.request = nil
	request.ended = reason
	if request.id == 0 {
		return
	}
	request.timer.Stop()
	closed := over{State: "closed", Reason: reason}
	if by != nil {
		closed.AnsweredOn = by.Name
	}
	r.Send(Progress{request.id, closed})
}

func (r *Request) progress() Progress {
	q := r.question
	q.RemainingMs = max(0, time.Until(r.expires).Milliseconds())
	q.DeviceConfirmed, q.Approved = r.confirmed, r.approved
	return Progress{r.id, q}
}

// The messages of a device that asks to be added, before its hello and after it: what its nonce
// hashes to, the nonce, and that the digits match. Each has to be exactly as it is described.

// ReadCommit reads the first one.
func ReadCommit(v js.Value) (commit []byte, group *Group, ok bool) {
	fields := v.Object()
	names := []string{"type", "commit"}
	if fields.Has("group") {
		names = append(names, "group")
		if group = readGroup(fields["group"].Object()); group == nil {
			return nil, nil, false
		}
	}
	commit = nonceOf(fields["commit"])
	return commit, group, only(fields, names...) && isOf(fields, "pair-commit") && commit != nil
}

// ReadReveal reads the nonce, and checks it against what was said before it.
func ReadReveal(v js.Value, commit []byte) (nonce []byte, ok bool) {
	fields := v.Object()
	nonce = nonceOf(fields["nonce"])
	sum := sha256.Sum256(nonce)
	return nonce, nonce != nil && only(fields, "type", "nonce") && isOf(fields, "pair-reveal") &&
		subtle.ConstantTimeCompare(sum[:], commit) == 1
}

// IsConfirm tells whether the device's user saw the same digits.
func IsConfirm(v js.Value) bool {
	fields := v.Object()
	return only(fields, "type") && isOf(fields, "pair-confirm")
}

func only(fields js.Object, names ...string) bool {
	return len(fields) == len(names) && !slices.ContainsFunc(names, func(name string) bool { return !fields.Has(name) })
}

func isOf(fields js.Object, kind string) bool {
	text, _ := fields["type"].String()
	return text == kind
}

func nonceOf(v js.Value) []byte {
	text, _ := v.String()
	if nonce, ok := relay.Decode(text); ok && len(nonce) == nonceBytes {
		return nonce
	}
	return nil
}

func readGroup(fields js.Object) *Group {
	id, _ := fields["id"].String()
	raw, ok := relay.Decode(id)
	hosts := fields["hosts"].Array()
	if !ok || len(raw) != 16 || !only(fields, "id", "hosts") || len(hosts) < 2 || len(hosts) > 16 {
		return nil
	}
	group := &Group{ID: id}
	for _, item := range hosts {
		host, _ := item.String()
		if !relay.IsHostID(host) || len(group.Hosts) > 0 && strings.Compare(group.Hosts[len(group.Hosts)-1], host) >= 0 {
			return nil
		}
		group.Hosts = append(group.Hosts, host)
	}
	return group
}
