package pairing

import (
	"crypto/rand"
	"encoding/base64"
	"sync"
	"time"
)

const (
	// codeLife is how long a code takes devices, and codeFailures how many handshakes with a wrong
	// secret void it.
	codeLife     = 5 * time.Minute
	codeFailures = 5
)

// Asking is a device that asks to be added, as the owner sees it.
type Asking struct {
	Name     string `json:"name"`
	Model    string `json:"model"`
	Kind     string `json:"kind"`
	Platform string `json:"platform"`
	// Known is set for one that is paired already.
	Known bool `json:"known"`
}

// State is how a code is doing, for whoever opened it: waiting, confirm, added or void.
type State struct {
	State string `json:"state"`
	// Link carries the code until ExpiresAt, in milliseconds since 1970.
	Link      string `json:"link,omitzero"`
	ExpiresAt int64  `json:"expiresAt,omitzero"`
	// Device is the one that asks, or the one that was added.
	Device any `json:"device,omitzero"`
	// Attempt names the question, and comes back with its answer.
	Attempt string `json:"attempt,omitzero"`
	// Code is the digits the device shows too.
	Code   string `json:"code,omitzero"`
	Reason string `json:"reason,omitzero"`
}

// Answer is what the owner said about a device: whether to add it, and under which name.
type Answer struct {
	Add     bool
	Name    string
	Attempt string
}

// Codes makes the codes devices pair with. There is one at a time, for one device.
type Codes struct {
	// Payload gives what a code says beside its secret.
	Payload func() Payload
	// Send tells whoever opened a code how it is doing. It is called in order, and may not block or
	// call back.
	Send func(opener int64, state State)

	mu   sync.Mutex
	code *Code
}

// Code is one code. Of its fields only the secret is read without the lock.
type Code struct {
	Secret [32]byte

	opener   int64
	expires  time.Time
	failures int
	timer    *time.Timer
	// attempt is the connection that holds the code, once it proved to have the secret.
	attempt *Attempt
}

// Attempt is the hold of one connection on a code.
type Attempt struct {
	code *Code
	id   string
	// asked and answered are how far its question is.
	asked, answered bool
	// answer takes the one answer, and is closed when the code went without.
	answer chan Answer
}

// wallClock is the time without what counts on while the computer sleeps, as not all systems do.
func wallClock() time.Time { return time.Now().Round(0) }

// Open makes a new code for this opener, in place of any other.
func (c *Codes) Open(opener int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.end("replaced")
	code := &Code{opener: opener, expires: wallClock().Add(codeLife)}
	rand.Read(code.Secret[:])
	c.code = code
	c.wait()
}

// Close voids the code of this opener.
func (c *Codes) Close(opener int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.code != nil && c.code.opener == opener {
		c.end("closed")
	}
}

// Stop voids the code, as when remote access ends.
func (c *Codes) Stop() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.end("stopped")
}

// Current is the code that the first message of a device may be made with, or nil.
func (c *Codes) Current() *Code {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.code == nil || !c.code.isOpen() {
		return nil
	}
	return c.code
}

func (c *Code) isOpen() bool { return c.attempt == nil && wallClock().Before(c.expires) }

// Failed counts a handshake that did not have the secret.
func (c *Codes) Failed(code *Code) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if code != c.code || code.attempt != nil {
		return
	}
	if code.failures++; code.failures >= codeFailures {
		c.end("attempts")
	}
}

// Claim holds the code for a connection that had the secret; nil when another one was faster, or the
// code is gone. Whoever has it must Release it.
func (c *Codes) Claim(code *Code) *Attempt {
	c.mu.Lock()
	defer c.mu.Unlock()
	if code != c.code || !code.isOpen() {
		return nil
	}
	id := make([]byte, 16)
	rand.Read(id)
	code.attempt = &Attempt{code: code, id: base64.RawURLEncoding.EncodeToString(id), answer: make(chan Answer, 1)}
	return code.attempt
}

func (c *Codes) holds(a *Attempt) bool { return c.code == a.code && a.code.attempt == a }

// Ask asks the owner whether to add the device, and shows them these digits if there are any. The
// answer comes on the channel, which closes without one when the code goes before.
func (c *Codes) Ask(a *Attempt, device Asking, digits string) <-chan Answer {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.holds(a) {
		gone := make(chan Answer)
		close(gone)
		return gone
	}
	a.asked = true
	c.Send(a.code.opener, State{State: "confirm", Device: device, Attempt: a.id, Code: digits})
	return a.answer
}

// Answer passes the owner's answer on, and tells whether it was waited for. After a no the code is
// void.
func (c *Codes) Answer(opener int64, answer Answer) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.code == nil || c.code.opener != opener {
		return false
	}
	a := c.code.attempt
	if a == nil || !a.asked || a.answered || a.id != answer.Attempt {
		return false
	}
	a.answered = true
	a.answer <- answer
	if !answer.Add {
		c.end("rejected")
	}
	return true
}

// Added tells that the device of an attempt was added, which ends the code.
func (c *Codes) Added(a *Attempt, device any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.holds(a) {
		c.clear()
		c.Send(a.code.opener, State{State: "added", Device: device})
	}
}

// Release is for a connection that is over. When it did not add its device, the code takes others.
func (c *Codes) Release(a *Attempt) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.holds(a) {
		return
	}
	close(a.answer)
	a.code.attempt = nil
	if !wallClock().Before(a.code.expires) {
		c.end("expired")
		return
	}
	c.wait()
}

// wait shows the code, and has it end in time. One that a device holds then is asked about to the end.
func (c *Codes) wait() {
	code := c.code
	payload := c.Payload()
	payload.Secret = code.Secret
	link, err := payload.Link()
	if err != nil {
		c.end("stopped")
		return
	}
	if code.timer != nil {
		code.timer.Stop()
	}
	code.timer = time.AfterFunc(time.Until(code.expires), func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.code == code && code.attempt == nil {
			c.end("expired")
		}
	})
	c.Send(code.opener, State{State: "waiting", Link: link, ExpiresAt: code.expires.UnixMilli()})
}

func (c *Codes) end(reason string) {
	if code := c.code; code != nil {
		c.clear()
		c.Send(code.opener, State{State: "void", Reason: reason})
	}
}

func (c *Codes) clear() {
	code := c.code
	if code.timer != nil {
		code.timer.Stop()
	}
	if code.attempt != nil {
		close(code.attempt.answer)
	}
	c.code = nil
}
