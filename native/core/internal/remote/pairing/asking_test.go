package pairing

import (
	"bytes"
	"crypto/sha256"
	"encoding/json/v2"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/protocol"
	"github.com/kettuai/kettu/native/core/internal/remote/relay"
)

// said gathers what the owner was told, in short.
type told []string

func (s *told) want(t *testing.T, want ...string) {
	t.Helper()
	if !slices.Equal(*s, want) {
		t.Errorf("says %q, not %q", *s, want)
	}
	*s = nil
}

func codes(said *told) *Codes {
	return &Codes{
		Payload: func() Payload { return Payload{Addresses: []protocol.Address{{Host: "10.0.0.2", Port: 4500}}} },
		Send: func(opener int64, state State) {
			*said = append(*said, strings.TrimSpace(fmt.Sprint(opener, " ", state.State, " ", state.Reason, state.Code)))
			if state.State == "waiting" && ReadLink(state.Link) == nil {
				*said = append(*said, "no link: "+state.Link)
			}
		},
	}
}

func TestCodePairsOneDevice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var said told
		c := codes(&said)
		c.Open(1)
		first := c.Current()
		c.Open(2)
		said.want(t, "1 waiting", "1 void replaced", "2 waiting")
		code := c.Current()
		if first.Secret == code.Secret || c.Claim(first) != nil {
			t.Error("a code goes on after it was replaced")
		}
		one := c.Claim(code)
		if one == nil || c.Claim(code) != nil || c.Current() != nil {
			t.Error("two devices hold one code")
		}
		// A connection that ends gives the code back.
		c.Release(one)
		two := c.Claim(code)
		answer := c.Ask(two, Asking{Name: "Phone"}, "123456")
		said.want(t, "2 waiting", "2 confirm 123456")
		if c.Answer(1, Answer{Add: true, Attempt: two.id}) || c.Answer(2, Answer{Add: true, Attempt: one.id}) || !c.Answer(2, Answer{Add: true, Name: "Mine", Attempt: two.id}) ||
			c.Answer(2, Answer{Add: true, Attempt: two.id}) {
			t.Error("takes an answer that is not to its question, or a second one")
		}
		if got, ok := <-answer; !ok || got.Name != "Mine" {
			t.Errorf("gives %+v", got)
		}
		c.Added(one, nil)
		c.Added(two, nil)
		c.Release(two)
		said.want(t, "2 added")
		if c.Current() != nil {
			t.Error("the code goes on after a device was added")
		}
	})
}

func TestCodeEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var said told
		c := codes(&said)
		c.Open(1)
		for range codeFailures {
			c.Failed(c.Current())
		}
		said.want(t, "1 waiting", "1 void attempts")

		c.Open(1)
		time.Sleep(codeLife)
		synctest.Wait()
		said.want(t, "1 waiting", "1 void expired")

		// A device that is asked about when the time is up is asked about to the end.
		c.Open(1)
		held := c.Claim(c.Current())
		answer := c.Ask(held, Asking{}, "")
		time.Sleep(codeLife + time.Second)
		synctest.Wait()
		said.want(t, "1 waiting", "1 confirm")
		c.Release(held)
		said.want(t, "1 void expired")
		if _, ok := <-answer; ok {
			t.Error("has an answer")
		}

		c.Open(1)
		held = c.Claim(c.Current())
		answer = c.Ask(held, Asking{}, "")
		c.Answer(1, Answer{Attempt: held.id})
		if got, ok := <-answer; !ok || got.Add {
			t.Errorf("gives %+v", got)
		}
		said.want(t, "1 waiting", "1 confirm", "1 void rejected")
		c.Open(1)
		held = c.Claim(c.Current())
		answer = c.Ask(held, Asking{}, "")
		c.Close(2)
		c.Stop()
		if _, ok := <-answer; ok {
			t.Error("goes on after remote access ended")
		}
		said.want(t, "1 waiting", "1 confirm", "1 void stopped")
	})
}

func requests(said *told) *Requests {
	r := &Requests{Send: func(p Progress) {
		switch request := p.Request.(type) {
		case question:
			*said = append(*said, fmt.Sprint(p.RequestID, " ", request.Code, " ", request.DeviceConfirmed, " ", request.Approved))
		case over:
			*said = append(*said, strings.TrimSpace(fmt.Sprint(p.RequestID, " ", request.Reason, " ", request.AnsweredOn)))
		}
	}}
	r.SetOn(true)
	return r
}

func TestRequestNeedsBothSides(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var said told
		r := requests(&said)
		ask := func() (*Request, <-chan Outcome) {
			request, refused := r.Claim()
			if refused != "" {
				t.Fatal(refused)
			}
			return request, r.Ask(request, Asking{Name: "Phone"}, "123456", Transcript{}, nil)
		}
		open := func(outcome <-chan Outcome) bool {
			synctest.Wait()
			return len(outcome) == 0
		}
		request, outcome := ask()
		if _, refused := r.Claim(); refused != "busy" {
			t.Error("holds two requests")
		}
		if r.Pending() == nil || !r.Answer(1, true, "One", nil) || r.Pending() != nil || !open(outcome) || r.Keep(request) {
			t.Error("does not wait for the device's user")
		}
		phone, other := &Approver{"a", "Phone"}, &Approver{"b", "Pad"}
		if r.Answer(1, false, "", phone) || !r.Answer(1, true, "Two", nil) || r.Answer(2, true, "", nil) {
			t.Error("another answer counts beside the first")
		}
		r.Confirm(request)
		if got := <-outcome; got != (Outcome{Name: "Two"}) || r.Answer(1, true, "Three", nil) || !r.Keep(request) || r.Keep(request) {
			t.Errorf("gives %+v", got)
		}
		r.Release(request)
		said.want(t, "1 123456 false false", "1 123456 true true", "1 added")

		// A yes is taken back while the device is being added.
		request, outcome = ask()
		r.Confirm(request)
		if !open(outcome) {
			t.Error("does not wait for the owner")
		}
		r.Answer(2, true, "", phone)
		<-outcome
		if r.Answer(2, false, "", other) || !r.Answer(2, false, "", phone) || r.Keep(request) || r.Ended(request) != Rejected {
			t.Error("adds a device whose owner said no")
		}
		said.want(t, "2 123456 false false", "2 123456 true false", "2 rejected Phone")

		// Two more that come to nothing, and the host rests.
		request, outcome = ask()
		time.Sleep(askFor)
		if got := <-outcome; got.Reason != Expired || r.Answer(3, true, "", nil) {
			t.Errorf("gives %+v", got)
		}
		request, outcome = ask()
		r.Release(request)
		if got := <-outcome; got.Reason != Cancelled {
			t.Errorf("gives %+v", got)
		}
		if _, refused := r.Claim(); refused != "cooling_down" {
			t.Error("goes on after three requests that came to nothing")
		}
		time.Sleep(restFor)
		request, refused := r.Claim()
		if refused != "" {
			t.Error("rests for too long")
		}
		said = nil
		r.Release(request)
		said.want(t)
		_, outcome = ask()
		r.SetOn(false)
		if got := <-outcome; got.Reason != Stopped || r.On() {
			t.Errorf("gives %+v", got)
		}
	})
}

func TestReadsTheExchangeStrictly(t *testing.T) {
	nonce := bytes.Repeat([]byte{7}, 32)
	sum := sha256.Sum256(nonce)
	text := func(v any) js.Value { b, _ := json.Marshal(v, json.Deterministic(true)); return b }
	hosts := []string{relay.IDOf(make([]byte, 16)), relay.IDOf(bytes.Repeat([]byte{1}, 16))}
	slices.Sort(hosts)
	group := func(id int, hosts ...string) map[string]any {
		return map[string]any{"id": relay.Encode(make([]byte, id)), "hosts": hosts}
	}
	commit := func(more ...any) js.Value {
		m := map[string]any{"type": "pair-commit", "commit": relay.Encode(sum[:])}
		for i := 0; i < len(more); i += 2 {
			m[more[i].(string)] = more[i+1]
		}
		return text(m)
	}
	if got, _, ok := ReadCommit(commit()); !ok || !bytes.Equal(got, sum[:]) {
		t.Error("does not read a commit")
	}
	if _, got, ok := ReadCommit(commit("group", group(16, hosts...))); !ok || !slices.Equal(got.Hosts, hosts) {
		t.Error("does not read a group")
	}
	for _, bad := range []js.Value{
		commit("more", 1), commit("type", "pair-reveal"), commit("commit", relay.Encode(nonce[1:])), commit("group", nil),
		commit("group", group(15, hosts...)), commit("group", group(16, hosts[0])), commit("group", group(16, hosts[1], hosts[0])),
		commit("group", group(16, hosts[0], hosts[0])), commit("group", group(16, hosts[0], "zz")), js.Value(`[]`), js.Value(`null`),
	} {
		if _, _, ok := ReadCommit(bad); ok {
			t.Errorf("reads %s", bad)
		}
	}
	reveal := func(nonce []byte) js.Value {
		return text(map[string]any{"type": "pair-reveal", "nonce": relay.Encode(nonce)})
	}
	if got, ok := ReadReveal(reveal(nonce), sum[:]); !ok || !bytes.Equal(got, nonce) {
		t.Error("does not read a nonce")
	}
	for _, bad := range []js.Value{reveal(sum[:]), reveal(nonce[1:]), reveal(nonce).With("more", js.Value("1")), js.Value(`{}`)} {
		if _, ok := ReadReveal(bad, sum[:]); ok {
			t.Errorf("reads %s", bad)
		}
	}
	if !IsConfirm(js.Value(`{"type":"pair-confirm"}`)) || IsConfirm(js.Value(`{"type":"pair-confirm","a":1}`)) {
		t.Error("does not read a confirmation as it is")
	}
}
