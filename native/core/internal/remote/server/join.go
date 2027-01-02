package server

import (
	"cmp"
	"crypto/rand"
	"encoding/base64"
	"slices"
	"time"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/channel"
	"github.com/kettuai/kettu/native/core/internal/remote/devices"
	"github.com/kettuai/kettu/native/core/internal/remote/noise"
	"github.com/kettuai/kettu/native/core/internal/remote/pairing"
	"github.com/kettuai/kettu/native/core/internal/remote/port"
	"github.com/kettuai/kettu/native/core/internal/remote/protocol"
	"github.com/kettuai/kettu/native/core/internal/remote/relay"
)

// accountPrologue has a handshake with it be no other: a device of the same account asks to be added.
const accountPrologue = "kettu-channel/1 discover"

// caller is who a connection's first message shows the device to be.
type caller struct {
	// known is the id of a device that is paired, or was.
	known string
	// attempt is the hold of a device that has the secret of the pairing code, and request that of one
	// of the same account. Both are given back in the end, whether it was added or not.
	attempt *pairing.Attempt
	code    *pairing.Code
	request *pairing.Request
	// refused is why a request is not taken now.
	refused string
	// key is the public key of a device that is not paired yet, and hash what only both sides of this
	// handshake have.
	key, hash []byte

	// What was exchanged before the hello of a device of the same account.
	digits     string
	transcript pairing.Transcript
	group      *pairing.Group
}

func (w *caller) joins() bool { return w.attempt != nil || w.request != nil }

// serve takes a connection through its handshake and hello into a session, and reads for that.
func (c *connection) serve() {
	s := c.server
	late := time.AfterFunc(s.Times.Hello, c.end)
	defer late.Stop()
	first, err := c.transport.Read()
	if err != nil {
		return
	}
	c.in.Add(int64(len(first)))
	who := &caller{}
	defer c.giveBack(who)
	if !c.answer(first, who) {
		// A key nobody knows, or no handshake at all. The log never has the key or where it came from.
		s.Refuse()
		return
	}
	if who.refused != "" {
		c.close(who.refused)
		return
	}
	if who.request != nil && c.exchange(who) != nil {
		return
	}
	text, err := c.readText()
	if err != nil {
		return
	}
	if c.hello = protocol.ReadHello(text); c.hello == nil {
		c.fail(who, protocol.Invalid)
		return
	}
	late.Stop()
	c.greet(who)
}

// giveBack lets others have the code or the request that this connection held.
func (c *connection) giveBack(who *caller) {
	c.end()
	if who.attempt != nil {
		c.server.Codes.Release(who.attempt)
	}
	if who.request != nil {
		c.server.Requests.Release(who.request)
	}
}

// answer finds out who made the first message and completes the handshake; false for a message that is
// nobody's.
func (c *connection) answer(first []byte, who *caller) bool {
	handshake := c.ofKnown(first, who)
	if handshake == nil {
		var ofAccount bool
		if handshake, ofAccount = c.ofAccount(first, who); ofAccount && handshake == nil {
			return false
		}
	}
	if handshake == nil && who.key == nil {
		handshake = c.withCode(first, who)
	}
	if handshake == nil {
		return false
	}
	reply, err := handshake.Write(nil)
	if err != nil {
		return false
	}
	send, receive, hash, err := handshake.Split()
	if err != nil {
		return false
	}
	who.hash = slices.Clone(hash)
	if c.write(reply) != nil {
		c.end() // Which the next read sees.
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.channel = channel.New(send, receive, c.write)
	return true
}

func (c *connection) begin(first []byte, options noise.Options) *noise.Handshake {
	options.Static = c.server.Key
	handshake, err := noise.New(options)
	if err != nil {
		return nil
	}
	if _, err := handshake.Read(first); err != nil {
		return nil
	}
	return handshake
}

// ofKnown is the handshake of a device that is paired or was, which hears that after its hello. Any
// other key it names is noted, as its message is then no try at the code.
func (c *connection) ofKnown(first []byte, who *caller) *noise.Handshake {
	return c.begin(first, noise.Options{Accept: func(key []byte) bool {
		if _, paired := c.server.Devices.WithKey(key); paired || c.server.Devices.WasRemoved(key) {
			who.known = devices.ID(key)
			c.mu.Lock()
			defer c.mu.Unlock()
			if paired {
				c.device = who.known
			}
			return true
		}
		who.key = slices.Clone(key)
		return false
	}})
}

// ofAccount is the handshake of a device of the same account; ofAccount is also true for one that the
// host does not take. Only a relay knows that a device is of the account.
func (c *connection) ofAccount(first []byte, who *caller) (handshake *noise.Handshake, ofAccount bool) {
	var key []byte
	handshake = c.begin(first, noise.Options{Prologue: accountPrologue, Accept: func(named []byte) bool {
		key = slices.Clone(named) // It decrypts with this prologue alone.
		return true
	}})
	if key == nil {
		return nil, false
	}
	requests := c.server.Requests
	if handshake == nil || !c.origin.relayed() || !requests.On() {
		return nil, true
	}
	who.key = key
	who.request, who.refused = requests.Claim()
	return handshake, true
}

// withCode is the handshake of a device that has the secret of the open code. One with another secret
// counts as a try.
func (c *connection) withCode(first []byte, who *caller) *noise.Handshake {
	code := c.server.Codes.Current()
	if code == nil {
		return nil
	}
	handshake := c.begin(first, noise.Options{Secret: code.Secret[:], Accept: func([]byte) bool { return true }})
	if handshake == nil {
		c.server.Codes.Failed(code)
		return nil
	}
	if who.attempt = c.server.Codes.Claim(code); who.attempt == nil {
		return nil
	}
	who.code, who.key = code, handshake.RemoteStatic()
	return handshake
}

// fail ends a connection. For one that paired with the code it was a try.
func (c *connection) fail(who *caller, reason string) {
	c.close(reason)
	if who.attempt != nil {
		c.server.Codes.Release(who.attempt)
		c.server.Codes.Failed(who.code)
	}
}

// exchange has both sides name a nonce before either knows the other's, so that nobody between them
// can choose the digits that both then show.
func (c *connection) exchange(who *caller) error {
	text, err := c.readText()
	if err != nil {
		return err
	}
	commit, group, ok := pairing.ReadCommit(text)
	// A device may ask several computers at once, but this has to be one of them.
	if own := c.server.Facts().RelayID; !ok || group != nil && (own == "" || !slices.Contains(group.Hosts, own)) {
		c.close(protocol.Invalid)
		return errClosing
	}
	nonce := make([]byte, len(commit))
	rand.Read(nonce)
	if err := c.say(struct {
		Type  string `json:"type"`
		Nonce string `json:"nonce"`
	}{"pair-nonce", relay.Encode(nonce)}); err != nil {
		return err
	}
	if text, err = c.readText(); err != nil {
		return err
	}
	theirs, ok := pairing.ReadReveal(text, commit)
	if !ok {
		c.close(protocol.Invalid)
		return errClosing
	}
	who.group = group
	who.digits = pairing.AccountDigits(who.hash, nonce, theirs)
	who.transcript = pairing.Transcript{
		Hash: relay.Encode(who.hash), HostNonce: relay.Encode(nonce), DeviceNonce: relay.Encode(theirs),
	}
	return nil
}

// greet answers a hello: it turns the device away, or opens or goes on with a session and reads for
// that until the connection ends.
func (c *connection) greet(who *caller) {
	s, hello := c.server, c.hello
	version, refused := hello.Agreed()
	if refused == "" && hello.Data && who.joins() {
		refused = protocol.Invalid // A lane is for devices that are paired.
	}
	if refused != "" {
		c.fail(who, refused)
		return
	}
	facts := s.Facts()
	paired := c.deviceID()
	if hello.Account != "" && facts.Account != "" && hello.Account != facts.Account {
		// This is no try at the code, and nobody is asked about the device.
		name := "a device"
		if paired != "" {
			s.Devices.Said(paired, &hello.Account, "")
			name = "device " + paired
		}
		s.Log("info", "Turned away "+name+" of another account")
		c.close(protocol.OtherAccount)
		return
	}
	device, err := c.find(who)
	if err != nil {
		return
	}
	c.mu.Lock()
	c.device = device.ID
	c.mu.Unlock()
	if !who.joins() {
		if s.holds(device.ID) {
			c.close(protocol.Unavailable)
			return
		}
		var account *string
		if hello.Account != "" {
			account = &hello.Account
		}
		if s.Devices.Said(device.ID, account, hello.Platform) {
			device.Platform = hello.Platform
		}
	}
	if hello.Data {
		c.serveLane(device, version, facts)
		return
	}
	if hello.Token != "" && version >= protocol.Resume && !who.joins() {
		joins := hello.Standby == "join"
		kept := s.named(hello.Token, device.ID, !joins)
		switch {
		case kept == nil && joins:
			return
		case kept != nil && joins && !kept.join(c):
			return
		case kept != nil && !joins && !kept.resume(c, hello.Received, hello.Standby == "keep"):
			// The device received what was never sent, so that session cannot go on.
			kept.end()
			kept = nil
		}
		if kept != nil {
			s.Changed()
			c.serveSession(kept)
			return
		}
	}
	agent, err := wait(c, c.openAgent(portDevice(device, hello)), nothing)
	if err != nil {
		return
	}
	if agent == nil {
		c.close(protocol.Unavailable)
		return
	}
	session := newSession(c, device, version, agent)
	if !s.began(c, session) {
		agent.Close()
		return
	}
	session.start(c)
	c.serveSession(session)
}

func nothing(js.Value) bool { return false }

// openAgent opens the device's port to the agent host, or none when that does not run. The port is
// closed when nobody waits for it any more.
func (c *connection) openAgent(device PortDevice) <-chan *port.Port {
	opened := make(chan *port.Port)
	go func() {
		agent, _ := c.server.Ports.Agent(c.ctx, device)
		select {
		case opened <- agent:
		case <-c.ctx.Done():
			if agent != nil {
				agent.Close()
			}
		}
	}()
	return opened
}

// serveSession reads what the device says to its session until the connection ends.
func (c *connection) serveSession(session *session) {
	defer session.left(c)
	for {
		message, err := c.read()
		if err != nil {
			return
		}
		session.receive(c, message)
	}
}

// find is the device that said hello. One that is not paired yet is added first, once the owner and,
// for one of the same account, its own user agreed.
func (c *connection) find(who *caller) (devices.Device, error) {
	s := c.server
	if !who.joins() {
		// It may have been removed, or paired again, since its handshake.
		device, ok := s.Devices.Get(who.known)
		if !ok {
			s.Log("info", "Told device "+who.known+" that it was removed")
			c.close(protocol.Removed)
			return device, errClosing
		}
		return device, nil
	}
	hello := c.hello
	if hello.Name == "" {
		c.fail(who, protocol.Invalid)
		return devices.Device{}, errClosing
	}
	_, known := s.Devices.WithKey(who.key)
	asking := pairing.Asking{Name: hello.Name, Model: hello.Model, Kind: hello.Kind, Platform: hello.Platform, Known: known}
	device := devices.Device{PublicKey: base64.StdEncoding.EncodeToString(who.key), Name: hello.Name,
		Model: hello.Model, Kind: hello.Kind, Platform: hello.Platform}
	if hello.Account != "" {
		device.Account = &hello.Account
	}
	if who.attempt != nil {
		return c.addByCode(who, asking, device)
	}
	return c.addByAccount(who, asking, device)
}

func named(device devices.Device, name string) devices.Device {
	device.Name = cmp.Or(protocol.DeviceName(js.Value(js.Stringify(name))), device.Name)
	return device
}

func (c *connection) addByCode(who *caller, asking pairing.Asking, device devices.Device) (devices.Device, error) {
	s := c.server
	answer, err := wait(c, s.Codes.Ask(who.attempt, asking, pairing.Digits(who.hash)), nothing)
	if err != nil {
		return device, err
	}
	if !answer.Add {
		c.close(protocol.Rejected)
		return device, errClosing
	}
	added, ok := s.AddDevice(named(device, answer.Name), "code", nil)
	if !ok {
		c.close(protocol.Invalid)
		return device, errClosing
	}
	s.Codes.Added(who.attempt, added)
	return added, nil
}

func (c *connection) addByAccount(who *caller, asking pairing.Asking, device devices.Device) (devices.Device, error) {
	s := c.server
	outcome, err := wait(c, s.Requests.Ask(who.request, asking, who.digits, who.transcript, who.group), func(message js.Value) bool {
		if !pairing.IsConfirm(message) {
			return false
		}
		s.Requests.Confirm(who.request)
		return true
	})
	if err != nil {
		return device, err
	}
	reason := outcome.Reason
	if reason == "" {
		added, ok := s.AddDevice(named(device, outcome.Name), "account", func() bool { return s.Requests.Keep(who.request) })
		if ok {
			return added, nil
		}
		// The owner took it back, or its time ran out, while it was being added.
		if reason = s.Requests.Ended(who.request); reason == "" || reason == "added" {
			c.close(protocol.Invalid)
			return device, errClosing
		}
	}
	switch reason {
	case pairing.Rejected:
		c.close(protocol.Rejected)
	case pairing.Stopped:
		c.close(protocol.Unavailable)
	}
	return device, errClosing
}
