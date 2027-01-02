package server

import (
	"encoding/base64"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/port"
	"github.com/kettuai/kettu/native/core/internal/remote/protocol"
)

func TestTurnsAwayWhomTheOwnerDisconnected(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := start(t)
		phone, lane := h.dial(h.key, nil, hello(4, "")), h.dial(h.key, nil, hello(4, `,"role":"data"`))
		synctest.Wait()
		if !phone.isWelcome() || !lane.isWelcome() || h.Lanes(h.id) != 1 {
			t.Fatalf("says %s and %s", phone.said(), lane.said())
		}
		h.DisconnectDevice(h.id)
		synctest.Wait()
		for _, d := range []*device{phone, lane, h.dial(h.key, nil, hello(4, ""))} {
			if synctest.Wait(); d.said() != closes("unavailable") || !d.isOver() {
				t.Errorf("says %s, over %v", d.said(), d.isOver())
			}
		}
		time.Sleep(29 * time.Second)
		early := h.dial(h.key, nil, hello(4, ""))
		time.Sleep(time.Second)
		late := h.dial(h.key, nil, hello(4, ""))
		synctest.Wait()
		if early.said() != closes("unavailable") || !late.isWelcome() {
			t.Errorf("says %s, then %s", early.said(), late.said())
		}
		if _, paired := h.Devices.Get(h.id); !paired {
			t.Error("the device is not paired any more")
		}
	})
}

func TestRemovesDevicesNotSeenForLong(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := start(t)
		go h.Watch()
		synctest.Wait()
		time.Sleep(unseenFor - time.Hour)
		// One that stays connected is seen, for as long as that takes.
		phone := h.dial(h.key, nil, hello(1, ""))
		time.Sleep(unseenFor + 2*time.Hour)
		if _, paired := h.Devices.Get(h.id); !paired || !phone.isWelcome() {
			t.Fatal("a connected device was removed")
		}
		phone.Close()
		time.Sleep(unseenFor - time.Minute)
		if _, paired := h.Devices.Get(h.id); !paired {
			t.Error("a device was removed too early")
		}
		time.Sleep(sweepEvery)
		if _, paired := h.Devices.Get(h.id); paired {
			t.Error("a device that nobody saw for 90 days is still paired")
		}
		again := h.dial(h.key, nil, hello(1, ""))
		if synctest.Wait(); again.said() != closes("removed") {
			t.Errorf("says %s", again.said())
		}
	})
}

func TestWaitsForADeviceThatWasLost(t *testing.T) {
	for _, test := range []struct {
		pace     string
		patience time.Duration
	}{{"50", time.Minute}, {"1000", 5 * time.Minute}} {
		synctest.Test(t, func(t *testing.T) {
			h := start(t)
			phone := h.dial(h.key, nil, hello(4, ""))
			synctest.Wait()
			phone.say(`{"type":"pace","ms":` + test.pace + `}`)
			// It stops to answer, which is noticed after a while.
			phone.mu.Lock()
			phone.mute = true
			phone.mu.Unlock()
			time.Sleep(usual.Quiet + usual.Silent + time.Second)
			if !phone.isOver() || len(h.Online()) != 0 || h.openPorts() != 1 {
				t.Fatalf("over %v, online %v, ports %d", phone.isOver(), h.Online(), h.openPorts())
			}
			h.tell(`{"type":"event","event":{"type":"one"}}`)
			time.Sleep(test.patience - 5*time.Second)
			back := h.dial(h.key, nil, hello(4, `,"resume":{"token":"`+phone.token()+`","received":0}`))
			synctest.Wait()
			if got := back.messages(); !strings.Contains(back.said(), `"resumed":{"request":0}`) || len(got) != 1 {
				t.Fatalf("says %s and %q", back.said(), got)
			}
			back.Close()
			time.Sleep(test.patience + time.Second)
			if h.openPorts() != 0 {
				t.Error("the session waits for ever")
			}
			late := h.dial(h.key, nil, hello(4, `,"resume":{"token":"`+back.token()+`","received":0}`))
			if synctest.Wait(); !late.isWelcome() || strings.Contains(late.said(), "resumed") {
				t.Errorf("says %s", late.said())
			}
		})
	}
}

func TestAnIdleLaneEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := start(t)
		lane := h.dial(h.key, nil, hello(4, `,"role":"data"`))
		time.Sleep(usual.LaneIdle - time.Second)
		if lane.isOver() || h.openPorts() != 0 {
			t.Fatalf("over %v, with %d ports: %q, %s", lane.isOver(), h.openPorts(), h.logs, lane.said())
		}
		time.Sleep(2 * time.Second)
		if !lane.isOver() || h.Lanes("") != 0 {
			t.Error("the lane stays")
		}
	})
}

func TestADeviceThatReadsNothingHoldsUpNobody(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := start(t)
		other := newKey(t)
		tablet, _ := h.Devices.Get(h.id)
		tablet.PublicKey = base64.StdEncoding.EncodeToString(other.PublicKey().Bytes())
		h.Devices.Add(tablet, nil)
		stuck, fine := h.dial(h.key, nil, hello(4, "")), h.dial(other, nil, hello(4, ""))
		synctest.Wait()
		close(stuck.deaf)
		for i := range 100 {
			h.tell(fmt.Sprintf(`{"type":"event","event":{"type":"n","n":%d,"text":%q}}`, i, strings.Repeat("x", 10_000)))
		}
		synctest.Wait()
		if got := len(fine.messages()); got != 100 || stuck.isOver() {
			t.Errorf("the other device got %d of 100", got)
		}
		// It is asked whether it is still there, and then waited for as one that was lost.
		time.Sleep(usual.Quiet + usual.Silent + time.Second)
		if !stuck.isOver() || fine.isOver() || h.openPorts() != 2 {
			t.Errorf("over %v and %v, with %d ports", stuck.isOver(), fine.isOver(), h.openPorts())
		}
	})
}

// The device moves between connections all the time while the agent host goes on, and gets every message
// once and in order.
func TestNothingIsLostOrRepeatedOnTheMove(t *testing.T) {
	h := start(t)
	const events = 3000
	phone := h.dial(h.key, nil, hello(4, ""))
	until(t, "the welcome", phone.isWelcome)
	go func() {
		for i := range events {
			h.tell(fmt.Sprintf(`{"type":"event","event":{"type":"n","n":%d}}`, i))
			if i%50 == 0 {
				time.Sleep(time.Millisecond)
			}
		}
	}()
	var got []string
	var standby *device
	token := phone.token()
	for moves := 0; len(got)+len(phone.messages()) < events; moves++ {
		time.Sleep(time.Duration(rand.IntN(3000)) * time.Microsecond)
		switch {
		case standby != nil && !standby.isOver() && rand.IntN(2) == 0:
			// The connection is lost, and the one that waits takes over.
			phone.Close()
			got = append(got, phone.messages()...)
			standby.say(fmt.Sprintf(`{"type":"standby.promote","received":%d}`, len(got)))
			phone, standby = standby, nil
		default:
			keep, before := "", phone
			if rand.IntN(2) == 0 {
				keep = `,"standby":"keep"`
			} else {
				before.Close()
			}
			// What comes on the old connection from here on, the device leaves out.
			got = append(got, before.messages()...)
			phone = h.dial(h.key, nil, hello(4, fmt.Sprintf(`,"resume":{"token":"%s","received":%d}%s`, token, len(got), keep)))
			if keep != "" {
				standby = before
				until(t, "the standby", func() bool { return before.said() == `{"type":"standby"}` || before.isOver() })
				before.mu.Lock()
				before.got = nil
				before.mu.Unlock()
			} else if standby != nil && standby.isOver() {
				standby = nil
			}
		}
		until(t, "another welcome", func() bool { return phone.isWelcome() || phone.isOver() })
		if phone.isOver() {
			t.Fatalf("move %d ended with %s", moves, phone.said())
		}
		token = phone.token()
		phone.say(fmt.Sprintf(`{"type":"ack","received":%d}`, len(got)))
	}
	got = append(got, phone.messages()...)
	for i, text := range got {
		if want := fmt.Sprintf(`{"type":"event","event":{"type":"n","n":%d}}`, i); text != want {
			t.Fatalf("message %d is %s", i, text)
		}
	}
	if len(got) != events {
		t.Errorf("got %d messages", len(got))
	}
}

// The agent host reads the same text, so nothing may look harmless here and be something else there.
func TestWhatDevicesMayNotAsk(t *testing.T) {
	for _, text := range []string{
		`{"type":"request","id":1,"method":"media.authorize","params":{}}`,
		`{"type":"request","id":1,"method":"projects.list","method":"media.open"}`,
		`{"type":"request","id":1,"m\u0065thod":"artifacts.\u0063ontent"}`,
		`{"type":"event","type":"request","id":1,"method":"artifacts.runtime"}`,
		`{"type":"request","id":1,"method":"attachments.add","params":{"source":{"grant\u0049d":"g"}}}`,
		`{"type":"request","id":1,"method":"files.upload","params":{"source":{}},"params":{"source":{"grantId":null}}}`,
		`{"type":"request","id":1,"method":"settings.update","params":{}}`,
		`{"type":"request","id":1,"method":"remoteDesktop.grant","params":{}}`,
	} {
		synctest.Test(t, func(t *testing.T) {
			h := start(t)
			phone := h.dial(h.key, nil, hello(4, ""))
			synctest.Wait()
			phone.say(text)
			synctest.Wait()
			if got := phone.messages(); len(got) != 1 || !strings.Contains(got[0], `"code":"forbidden"`) {
				t.Errorf("%s gives %q", text, got)
			}
			if len(h.asked) != 0 {
				t.Errorf("%s reached the agent host as %q", text, h.asked)
			}
		})
	}
}

// Negative ids are the session's own on the port.
func TestTakesNoRequestInTheSessionsName(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := start(t)
		phone := h.dial(h.key, nil, hello(4, ""))
		synctest.Wait()
		for _, id := range []string{"-1", `"1"`, "1.5", "null", "9007199254740993"} {
			phone.say(`{"type":"request","id":` + id + `,"method":"projects.list"}`)
		}
		phone.say(`{"type":"response","id":1,"result":{}}`)
		if synctest.Wait(); len(h.asked) != 0 || len(phone.messages()) != 0 {
			t.Errorf("the agent host got %q, and the device %q", h.asked, phone.messages())
		}
	})
}

func TestAStolenTokenIsOfNoUse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := start(t)
		other := newKey(t)
		tablet, _ := h.Devices.Get(h.id)
		tablet.PublicKey = base64.StdEncoding.EncodeToString(other.PublicKey().Bytes())
		h.Devices.Add(tablet, nil)
		phone := h.dial(h.key, nil, hello(4, ""))
		synctest.Wait()
		resume := `,"resume":{"token":"` + phone.token() + `","received":0}`
		thief := h.dial(other, nil, hello(4, resume))
		joins := h.dial(other, nil, hello(4, resume+`,"standby":"join"`))
		stranger := h.dial(newKey(t), nil, hello(4, resume))
		synctest.Wait()
		if strings.Contains(thief.said(), "resumed") || !joins.isOver() || stranger != nil || phone.isOver() {
			t.Errorf("says %s, join over %v, stranger %v, phone over %v", thief.said(), joins.isOver(), stranger, phone.isOver())
		}
		// A token is spent by its use.
		h.dial(h.key, nil, hello(4, resume))
		again := h.dial(h.key, nil, hello(4, resume))
		if synctest.Wait(); !again.isWelcome() || strings.Contains(again.said(), "resumed") {
			t.Errorf("says %s", again.said())
		}
	})
}

func TestHearsNothingMoreOfAnEndedSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := start(t)
		var ports []*port.Port
		h.answer = func(p *port.Port, m message) { ports = append(ports, p) }
		phone := h.dial(h.key, nil, hello(4, ""))
		synctest.Wait()
		phone.say(`{"type":"request","id":1,"method":"projects.list"}`)
		synctest.Wait()
		h.RemoveDevice(h.id, "owner")
		synctest.Wait()
		if phone.said() != closes(protocol.Removed) || h.openPorts() != 0 || len(h.Reports()) != 0 {
			t.Errorf("says %s, with %d ports", phone.said(), h.openPorts())
		}
		ports[0].Send(js.Value(`{"type":"response","id":1,"result":1}`))
		h.Event(js.Value(`{"type":"x"}`), h.id, "")
		if synctest.Wait(); len(phone.messages()) != 0 {
			t.Errorf("got %q", phone.messages())
		}
	})
}

// Whatever a paired device says, the host goes on, and answers the next one.
func FuzzSession(f *testing.F) {
	for _, text := range []string{
		`{"type":"request","id":1,"method":"sessions.show","params":{"sessionIds":["a",1,null],"opened":{}}}`,
		`{"type":"request","id":2,"method":"bots.show","params":{"botId":"b","chatSessionId":null}}`,
		`{"type":"request","id":3,"method":"terminals.attach","params":{"id":"t"}}`,
		`{"type":"request","id":4,"method":"x","params":[{"$stream":1},[{"$stream":1}]]}`,
		`{"type":"stream.open","stream":1,"size":3}`, `{"type":"stream.end","stream":1}`, `{"type":"stream.cancel","stream":2}`,
		`{"type":"pace","ms":1e308}`, `{"type":"pace","ms":-5}`, `{"type":"ack","received":9007199254740991}`,
		`{"type":"standby.promote","received":0}`, `{"type":"rename","name":"\ud800"}`, `{"type":"relay.prefer"}`, `[]`, `"request"`, `0`,
	} {
		f.Add(text)
	}
	f.Fuzz(func(t *testing.T, text string) {
		h := start(t)
		phone := h.dial(h.key, nil, hello(4, ""))
		until(t, "the welcome", phone.isWelcome)
		phone.say(text)
		phone.say(`{"type":"request","id":900,"method":"last"}`)
		until(t, "an answer", func() bool {
			return phone.isOver() || slices.ContainsFunc(phone.messages(), func(m string) bool { return strings.Contains(m, "900") })
		})
		phone.Close()
		again := h.dial(h.key, nil, hello(1, ""))
		until(t, "another welcome", again.isWelcome)
	})
}
