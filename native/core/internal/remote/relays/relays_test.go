package relays

import (
	"bytes"
	"crypto/ed25519"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"

	"github.com/kettuai/kettu/native/core/internal/remote/relay"
	"github.com/kettuai/kettu/native/core/internal/remote/wire"
)

const (
	main  = "http://relay.kettu.test"
	hk    = "http://hk.kettu.test"
	tokyo = "http://tyo.kettu.test"
)

// seen is what a Host told its owner.
type seen struct {
	mu      sync.Mutex
	all     []string
	profile *relay.Profile
}

func (s *seen) add(format string, values ...any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.all = append(s.all, fmt.Sprintf(format, values...))
}

func (s *seen) take() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	all := s.all
	s.all = nil
	return all
}

func start(t *testing.T, w *world, change func(*Options)) (*Host, *seen) {
	s := &seen{}
	options := Options{Kind: Planned, Main: main, Net: w.net(),
		Key: ed25519.NewKeyFromSeed(bytes.Repeat([]byte{7}, ed25519.SeedSize)),
		// A device says one thing, and hears the same.
		Accept: func(device *wire.Socket, origin string) {
			s.add("device through %s", origin)
			for {
				message, err := device.Read()
				if err != nil || device.Write(message) != nil {
					return
				}
			}
		},
		Profile: func() *relay.Profile {
			s.mu.Lock()
			defer s.mu.Unlock()
			return s.profile
		},
		Changed:      func() {},
		Drained:      func() { s.add("drained") },
		Failed:       func() { s.add("failed") },
		Connected:    func(region relay.Region, ok bool) { s.add("%s connected: %v", region.ID, ok) },
		Measured:     func(relay.Region, int64) {},
		Unauthorized: func(token string) { s.add("refused %s", token) },
		Log:          func(_, text string) { s.add("%s", text) },
	}
	if change != nil {
		change(&options)
	}
	h := New(options)
	t.Cleanup(func() {
		h.Stop()
		synctest.Wait()
		h.Net.Rest()
	})
	return h, s
}

// states writes how each relay is doing.
func states(h *Host) string {
	var all []string
	for _, status := range h.Status() {
		state := status.ID + " " + status.Connection.State
		if status.Connection.Error != "" {
			state += ": " + status.Connection.Error
		}
		all = append(all, state)
	}
	return strings.Join(all, ", ")
}

func want(t *testing.T, what string, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s: %q, want %q", what, got, want)
	}
}

func region(id, url string) relay.Region { return relay.Region{ID: id, URL: url} }

// passes lets this much time go by, and everything that it brings about.
func passes(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}

func TestSignsIn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		first, second := w.relay(main), w.relay(hk)
		h, s := start(t, w, nil)
		h.SetPlan([]relay.Region{region("main", main), region("hk", hk)})
		passes(time.Hour)
		want(t, "without a token", states(h), "main connecting, hk connecting")
		want(t, "tries", first.tried(), 0)
		h.SetToken("one")
		passes(time.Second)
		want(t, "with a token", states(h), "main connected, hk connected")
		want(t, "told", sorted(s.take()), []string{"hk connected: true", "main connected: true"})
		if legs := h.Legs(); len(legs) != 2 || legs[0].RTT == nil || *legs[0].RTT != 0 {
			t.Errorf("legs: %+v", legs)
		}

		first.heard()
		h.SetToken("two")
		passes(time.Second)
		want(t, "the next token", first.heard(), []string{`{"type":"token","token":"two"}`})

		device := first.device()
		device.Write(t.Context(), websocket.MessageText, []byte(relay.Pong)) // The relay's own, as it may come.
		device.Write(t.Context(), websocket.MessageBinary, []byte("hello"))
		_, said, err := device.Read(t.Context())
		want(t, "a device hears", string(said), "hello")
		want(t, "accepted", s.take(), []string{"device through " + main})
		if err != nil {
			t.Fatal(err)
		}

		h.SetToken("")
		if _, _, err = device.Read(t.Context()); websocket.CloseStatus(err) != websocket.StatusNormalClosure {
			t.Error("the device of a relay that was signed out of:", err)
		}
		passes(time.Hour)
		want(t, "signed out", states(h), "main connecting, hk connecting")
		want(t, "told", s.take(), []string(nil))
		second.heard()
		h.SetToken("three")
		passes(0)
		want(t, "signed in again", states(h), "main connected, hk connected")
		if said := second.heard(); len(said) != 1 || !strings.HasSuffix(said[0], `"token":"three"}`) {
			t.Error(said)
		}
	})
}

func sorted(list []string) []string {
	slices.Sort(list)
	return list
}

func TestTriesAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		r := w.relay(main)
		r.down = true
		h, s := start(t, w, nil)
		h.SetPlan([]relay.Region{region("main", main)})
		h.SetToken("one")
		passes(0)
		want(t, "down", states(h), "main retrying: unreachable")
		want(t, "told", s.take(), []string{"main connected: false", "failed"})
		for i, after := range []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second, 4 * time.Second,
			8 * time.Second, 16 * time.Second, 30 * time.Second, 30 * time.Second} {
			passes(after - time.Millisecond)
			want(t, fmt.Sprint("tries before ", after), r.tried(), i+1)
			passes(time.Millisecond)
			want(t, fmt.Sprint("tries after ", after), r.tried(), i+2)
		}
		if told := s.take(); slices.Contains(told, "main connected: false") {
			t.Error("one outage was counted more than once a day:", told)
		}
		passes(24 * time.Hour)
		if told := s.take(); len(slices.DeleteFunc(told, func(s string) bool { return s == "failed" })) != 1 {
			t.Error("the next day it is counted once:", told)
		}
		r.set(func() { r.down = false })
		h.Retry()
		passes(0)
		want(t, "up again", states(h), "main connected")

		// Anything but what a relay says ends the socket.
		r.tell("{}")
		passes(0)
		want(t, "misread", states(h), "main retrying: closed")
		passes(firstWait)
		want(t, "after that", states(h), "main connected")

		r.set(func() { r.silent = true })
		r.close(1001)
		passes(firstWait)
		tries := r.tried()
		passes(signInFor - time.Millisecond)
		want(t, "tries while silent", r.tried(), tries)
		passes(time.Millisecond)
		want(t, "silent", states(h), "main retrying: no_answer")
	})
}

func TestKeepsAlive(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		r := w.relay(main)
		h, _ := start(t, w, nil)
		h.SetPlan([]relay.Region{region("main", main)})
		h.SetToken("one")
		passes(0)
		r.set(func() { want(t, "pings at once", r.pings, 1); r.pings = 0 })
		passes(5 * pingEvery)
		r.set(func() { want(t, "pings", r.pings, 5); r.deaf = true })
		passes(pingEvery + pongFor - time.Millisecond)
		want(t, "before it is late", states(h), "main connected")
		passes(time.Millisecond)
		want(t, "late", states(h), "main retrying: no_answer")

		// After the computer's sleep, what is still connected is asked at once.
		r.set(func() { r.deaf = false })
		h.Resume()
		passes(0)
		want(t, "retried", states(h), "main connected")
		r.set(func() { r.deaf = true })
		h.Resume()
		passes(pongFor)
		want(t, "half open", states(h), "main retrying: no_answer")

		// Measuring waits for the answer, or for none.
		r.set(func() { r.deaf = false })
		h.Retry()
		passes(0)
		h.mu.Lock()
		h.controls[0].rtts = []int64{900, 800, 700}
		h.mu.Unlock()
		h.Measure()
		want(t, "measured", *h.Legs()[0].RTT, int64(0))
		r.set(func() { r.deaf = true })
		began := time.Now()
		h.Measure()
		want(t, "measured without an answer", time.Since(began), pongFor)
		h.SetToken("")
		h.Measure()
	})
}

func TestRefused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		r := w.relay(main)
		r.takes = func(token string) bool { return token == "good" }
		h, s := start(t, w, nil)
		h.SetPlan([]relay.Region{region("main", main)})
		h.SetToken("bad")
		passes(0)
		want(t, "refused", states(h), "main refused: unauthorized")
		want(t, "told", s.take(), []string{"main connected: false", "refused bad"})
		passes(refusedWait - time.Millisecond)
		want(t, "tries", r.tried(), 1)
		h.SetToken("good")
		passes(0)
		want(t, "with another", states(h), "main connected")
		s.take()

		// A token that comes while the last one is refused is tried at once, and nothing said of that.
		h.SetToken("")
		r.set(func() {
			r.takes = func(token string) bool {
				if token == "late" {
					go h.SetToken("good")
					time.Sleep(time.Millisecond)
				}
				return token == "good"
			}
		})
		h.SetToken("late")
		passes(time.Second)
		want(t, "a newer one", states(h), "main connected")
		want(t, "told", s.take(), []string{"main connected: true"})

		for range conflicts - 1 {
			r.close(4409)
			passes(0)
			want(t, "replaced", states(h), "main retrying: replaced")
			passes(refusedWait)
			want(t, "back", states(h), "main connected")
		}
		r.close(4409)
		passes(time.Hour)
		want(t, "replaced too often", states(h), "main conflict")
		h.SetToken("better")
		h.Resume()
		passes(time.Hour)
		want(t, "still", states(h), "main conflict")
		h.SetToken("good")
		h.Retry()
		passes(0)
		want(t, "retried", states(h), "main connected")
		r.close(4429)
		passes(0)
		want(t, "too many", states(h), "main refused: too_many")
	})
}

func TestLeaves(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		w.relay(main)
		first, second := w.relay(hk), w.relay(tokyo)
		h, s := start(t, w, nil)
		three := []relay.Region{region("main", main), region("hk", hk), region("tyo", tokyo)}
		h.SetPlan(three)
		h.SetToken("one")
		passes(0)
		s.take()

		// Another name is no reason to connect again.
		named := slices.Clone(three)
		named[1].Name, named[1].Names = "Hong Kong", map[string]string{"zh-CN": "香港"}
		tries := first.tried()
		h.SetPlan(named)
		passes(0)
		want(t, "tries after it got a name", first.tried(), tries)
		want(t, "its name", h.Status()[1].Name, "Hong Kong")

		// One that drains is left at once without devices, and with them once they are gone.
		first.tell(`{"type":"drain"}`)
		passes(0)
		want(t, "drained", states(h), "main connected, tyo connected")
		want(t, "told", s.take(), []string{"Relay region hk is draining; signing in elsewhere", "drained"})
		first.set(func() { want(t, "its host", first.host == nil, true) })
		device := second.device()
		second.tell(`{"type":"drain"}`)
		passes(0)
		want(t, "drained with a device", states(h), "main connected")
		device.Write(t.Context(), websocket.MessageBinary, []byte("still here"))
		if _, said, err := device.Read(t.Context()); err != nil || string(said) != "still here" {
			t.Error(string(said), err)
		}
		second.heard()
		h.SetToken("two")
		passes(0)
		want(t, "what the one that is left hears", second.heard(), []string(nil))
		device.Close(1000, "")
		passes(0)
		second.set(func() { want(t, "its host", second.host == nil, true) })
		passes(DrainedFor)
		want(t, "later", states(h), "main connected, hk connected, tyo connected")

		device = second.device()
		passes(0)
		h.SetPlan(three[:1])
		passes(leaveFor - time.Millisecond)
		second.set(func() { want(t, "its host is there", second.host != nil, true) })
		h.SetPlan(three)
		passes(time.Hour)
		want(t, "one that is back", states(h), "main connected, hk connected, tyo connected")
		device.Write(t.Context(), websocket.MessageBinary, []byte("and here"))
		if _, _, err := device.Read(t.Context()); err != nil {
			t.Error(err)
		}
		h.SetPlan(three[:1])
		passes(leaveFor)
		if _, _, err := device.Read(t.Context()); websocket.CloseStatus(err) != websocket.StatusNormalClosure {
			t.Error("a device of a relay that was left:", err)
		}

		// The main relay stays, whatever it says.
		tries = len(h.Status())
		w.at["relay.kettu.test:80"].tell(`{"type":"drain"}`)
		passes(0)
		if h.Kind = Listed; tries != 1 {
			t.Error(tries)
		}
	})
}

func TestListed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		r := w.relay(main)
		w.relay(hk)
		w.relay(tokyo)
		r.regions = []string{main, hk, "http://relay.example.test"}
		h, s := start(t, w, func(o *Options) { o.Kind = Listed })
		h.SetToken("one")
		passes(0)
		want(t, "listed", states(h), "r0 connected, r1 connected")
		h.SetPlan([]relay.Region{region("main", main), region("tyo", tokyo)})
		passes(0)
		want(t, "planned", states(h), "main connected, tyo connected")
		h.SetPlan(nil)
		passes(0)
		want(t, "without a plan", states(h), "r0 connected, r1 connected")
		r.tell(`{"type":"drain"}`)
		passes(0)
		want(t, "a main relay that drains", states(h), "r0 connected, r1 connected")
		r.set(func() { r.features = append(r.features, relay.TokensFeature) })
		passes(regionsEvery)
		want(t, "one that has a signed list", states(h), "main connected")
		r.set(func() { r.regions, r.features = nil, nil })
		w.mu.Lock()
		clear(w.at)
		w.mu.Unlock()
		s.take()
		passes(regionsEvery)
		if told := s.take(); len(told) != 1 || !strings.HasPrefix(told[0], "Cannot read the relay regions: ") {
			t.Error(told)
		}
	})
}

func TestProfile(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		r := w.relay(main)
		r.features = nil
		own := relay.Region{ID: "own", URL: main}
		h, s := start(t, w, func(o *Options) { o.Kind, o.Relay = Own, own })
		tell := func(name string) {
			s.mu.Lock()
			s.profile = nil
			if name != "" {
				s.profile = &relay.Profile{Key: "k", Name: name, Platform: "linux"}
			}
			s.mu.Unlock()
			h.ProfileChanged()
			passes(0)
		}
		profiles := func() (all []string) {
			for _, said := range r.heard() {
				if strings.Contains(said, "profile") {
					all = append(all, said)
				}
			}
			return all
		}
		h.SetPlan(nil)
		h.SetToken("one")
		passes(0)
		want(t, "the owner's", states(h), "own connected")
		tell("Studio")
		want(t, "a relay that lists no hosts hears", profiles(), []string(nil))

		// It learns to when it is updated, for which it closes.
		r.set(func() { r.features = []string{relay.HostsFeature} })
		r.close(1001)
		passes(firstWait)
		studio := `{"type":"profile","profile":{"key":"k","name":"Studio","platform":"linux"}}`
		want(t, "updated, it hears", profiles(), []string{studio})
		tell("Studio")
		want(t, "the same again", profiles(), []string(nil))
		tell("")
		want(t, "hidden", profiles(), []string{`{"type":"profile","profile":null}`})
		r.close(1001)
		passes(firstWait)
		want(t, "hidden from the start", profiles(), []string(nil))
	})
}
