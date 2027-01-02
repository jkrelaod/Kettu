package outbox

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/channel"
	"github.com/kettuai/kettu/native/core/internal/remote/rpc"
)

// wireOf keeps what it is given in short. With held it takes one message for each that comes there.
type wireOf struct {
	mu   sync.Mutex
	got  []string
	held chan bool
}

func (w *wireOf) SendText(text []byte, _ channel.Priority) error { return w.take(string(text)) }

func (w *wireOf) SendBytes(stream uint32, data []byte) error {
	return w.take(fmt.Sprintf("%d:%d", stream, len(data)))
}

func (w *wireOf) take(message string) error {
	if w.held != nil {
		<-w.held
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.got = append(w.got, message)
	return nil
}

// since gives what was written since the last call, once nothing goes on any more.
func (w *wireOf) since() []string {
	synctest.Wait()
	w.mu.Lock()
	defer w.mu.Unlock()
	got := w.got
	w.got = nil
	return got
}

func (w *wireOf) want(t *testing.T, want ...string) {
	t.Helper()
	if got := w.since(); !slices.Equal(got, want) {
		t.Errorf("writes %.400q, not %.400q", got, want)
	}
}

// begin runs an outbox in a bubble, and gives a function that cuts its connection.
func begin(t *testing.T, o *Outbox, w *wireOf, received int64) (cut func()) {
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error)
	go func() { done <- o.Run(ctx, w, received) }()
	synctest.Wait()
	return func() {
		cancel()
		<-done
	}
}

func event(body string) js.Value { return js.Value(`{"type":"event","event":` + body + `}`) }

func patches(session string, seq int, patches string) js.Value {
	return event(fmt.Sprintf(`{"type":"session.patches","batch":{"sessionId":"%s","seq":%d,"patches":[%s]}}`, session, seq, patches))
}

func TestGoesOnWhereItWasCut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o, first, second := New(Options{Acks: true}), &wireOf{}, &wireOf{}
		cut := begin(t, o, first, 0)
		for i := range int64(4) {
			o.Answer(i, nil, Trace{})
		}
		synctest.Wait()
		o.Ack(2)
		cut()
		o.Send(event(`{"type":"late"}`))
		first.since()
		for received, want := range []bool{false, false, true, true, true, false} {
			if o.Resumes(int64(received)) != want {
				t.Errorf("a device that has %d can go on: %v", received, !want)
			}
		}
		defer begin(t, o, second, 3)()
		second.want(t, `{"type":"response","id":3,"result":null}`, `{"type":"event","event":{"type":"late"}}`)
	})
}

func TestMergesPatchesAtThePaceAsked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o, w := New(Options{Acks: true}), &wireOf{}
		defer begin(t, o, w, 0)()
		o.Pace(200 * time.Millisecond)
		text := func(text string) string { return `{"op":"entry.appendText","id":"e","text":"` + text + `"}` }
		first := patches("s", 1, text("a"))
		o.Send(first)
		w.want(t, string(first))
		o.Send(patches("s", 2, text(`b\ud83d`)+`,{"op":"entry.update","id":"f","changes":{"title":"x","n":1}}`))
		o.Send(patches("s", 3, `{"op":"entry.update","id":"f","changes":{"n":2}}`))
		o.Send(patches("s", 4, text("c")+","+text("d")))
		time.Sleep(199 * time.Millisecond)
		w.want(t)
		time.Sleep(time.Millisecond)
		w.want(t, `{"type":"event","event":{"type":"session.patches","batch":{"sessionId":"s","seq":4,"from":2,"patches":[`+
			text(`b\ud83d`)+`,{"op":"entry.update","id":"f","changes":{"title":"x","n":2}},`+text("cd")+`]}}}`)
		// Anything else that waits ends the wait.
		o.Send(patches("s", 5, text("e")))
		o.Send(event(`{"type":"other"}`))
		if got := w.since(); len(got) != 2 {
			t.Errorf("writes %q", got)
		}
	})
}

func TestKeepsTheEndOfLongOutput(t *testing.T) {
	half := strings.Repeat("x", outputLimit)
	output := func(text string) js.Value {
		return js.Value(`[{"op":"entry.appendOutput","id":"e","text":` + js.Stringify(text) + `}]`)
	}
	merged := merge([]js.Value{output(half), output("y😀" + half)})
	text, _ := js.Value(merged[0].append(nil)).Fields("text")[0].String()
	if len(merged) != 1 || text != "😀"+half {
		t.Errorf("leaves %d patches of %d characters, which begin with %.10q", len(merged), len(text), text)
	}
}

func TestOrder(t *testing.T) {
	long := strings.Repeat("x", 100<<10)
	type send func(o *Outbox)
	say := func(text js.Value) send { return func(o *Outbox) { o.Send(text) } }
	answer := func(id int64, result string, trace Trace) send {
		return func(o *Outbox) { o.Answer(id, js.Value(result), trace) }
	}
	output := say(event(`{"type":"terminal.data","id":"t","data":"` + long + `"}`))
	list := answer(1, `"`+long+`"`, Trace{Name: "files.list"})
	summary := func(id string, rev, asks int) js.Value {
		return event(fmt.Sprintf(`{"type":"session.summary","summary":{"id":"%s","permissionCount":%d},"rev":%d}`, id, asks, rev))
	}
	for name, test := range map[string]struct {
		send []send
		want []string
	}{
		"small answers pass long ones": {
			[]send{list, answer(2, `1`, Trace{Name: "sessions.send"})}, []string{`"id":2`, `"id":1`}},
		"a session that is opened passes a list": {
			[]send{list, answer(2, `"`+long+`"`, Trace{Name: "sessions.open"})}, []string{`"id":2`, `"id":1`}},
		"patches stay behind the answer about their session": {
			[]send{answer(1, `"`+long+`"`, Trace{Name: "sessions.open", Session: "s"}), say(patches("s", 1, ``)), say(patches("r", 1, ``))},
			[]string{`"sessionId":"r"`, `"id":1`, `"sessionId":"s"`}},
		"a terminal is attached behind its output": {
			[]send{output, answer(1, `{}`, Trace{Name: "terminals.attach", Terminal: "t"}), answer(2, `{}`, Trace{Name: "terminals.attach", Terminal: "u"})},
			[]string{`"id":2`, `terminal.data`, `"id":1`}},
		"of a state only the newest goes": {
			[]send{say(summary("a", 1, 0)), say(summary("b", 2, 0)), say(summary("a", 3, 0))},
			[]string{`{"id":"b","permissionCount":0},"rev":2}`, `{"id":"a","permissionCount":0},"rev":3}`}},
		"what passes earlier changes of the list does not name its revision": {
			[]send{say(summary("a", 1, 0)), say(summary("b", 2, 1))},
			[]string{`"permissionCount":1}}}`, `"rev":1}`}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				o, w := New(Options{Acks: true}), &wireOf{}
				for _, send := range test.send {
					send(o)
				}
				defer begin(t, o, w, 0)()
				got := w.since()
				for i, want := range test.want {
					if len(got) != len(test.want) || !strings.Contains(got[i], want) {
						t.Fatalf("writes %.200q", got)
					}
				}
			})
		})
	}
}

func TestDropsPatchesForADeviceThatFellBehind(t *testing.T) {
	dropped, behind := 0, 0
	o := New(Options{Acks: true, Dropped: func(n int) { dropped += n }, Behind: func() { behind++ }})
	long := strings.Repeat("x", 200<<10)
	for i := range 50 {
		o.Send(patches(fmt.Sprint(i), 1, `{"op":"entry.appendText","id":"e","text":"`+long+`"}`))
	}
	if dropped == 0 || behind > 0 || !o.line.waiting[0].resync {
		t.Errorf("drops %d, behind %d", dropped, behind)
	}
	for i := range int64(40) {
		o.Answer(i, js.Value(`"`+long+long+long+long+long+`"`), Trace{})
	}
	if behind == 0 {
		t.Error("keeps whatever it is given")
	}
	if err := o.Answer(1, js.Value(strings.Repeat(" ", channel.MaxMessage)+"1"), Trace{}); err != ErrTooLong {
		t.Error(err)
	}
}

func TestHoldsStreamsBack(t *testing.T) {
	// Without acknowledgements what was written makes room, and with them only what arrived does.
	for acks, want := range map[bool][3]int{true: {3, 3, 5}, false: {3, 6, 6}} {
		synctest.Test(t, func(t *testing.T) {
			o, w := New(Options{Acks: acks}), &wireOf{held: make(chan bool)}
			defer begin(t, o, w, 0)()
			ctx, cancel := context.WithCancel(t.Context())
			sent, failed := [3]int{}, error(nil)
			now := 0
			go func() {
				for failed == nil {
					if failed = o.SendBytes(ctx, 2, make([]byte, 1000), 2500); failed == nil {
						now++
					}
				}
			}()
			synctest.Wait()
			sent[0] = now
			w.held <- true
			w.held <- true
			synctest.Wait()
			sent[1] = now
			o.Ack(2)
			synctest.Wait()
			sent[2] = now
			cancel()
			synctest.Wait()
			if sent != want || !errors.Is(failed, context.Canceled) {
				t.Errorf("with acks %v sends %v, not %v, and ends with %v", acks, sent, want, failed)
			}
			close(w.held)
		})
	}
}

func TestFlush(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o, w := New(Options{Acks: true}), &wireOf{}
		cut := begin(t, o, w, 0)
		flushed := 0
		flush := func() {
			go func() { o.Flush(t.Context()); flushed++ }()
			synctest.Wait()
		}
		o.Fail(1, &rpc.Error{Code: "internal", Message: "no", Log: "not for the device"}, Trace{})
		w.want(t, `{"type":"error","id":1,"error":{"code":"internal","message":"no"}}`)
		if flush(); flushed != 0 {
			t.Error("does not wait for the device")
		}
		o.Ack(1)
		if synctest.Wait(); flushed != 1 {
			t.Error("waits for more than the device has")
		}
		o.Send(event(`{}`))
		flush()
		cut()
		if synctest.Wait(); flushed != 2 {
			t.Error("waits for a connection that is gone")
		}
		o.Close()
		if err := o.Send(event(`{}`)); err == nil {
			t.Error("takes more after its end")
		}
	})
}
