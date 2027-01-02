package forward

import (
	"context"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/rpc"
	"github.com/kettuai/kettu/native/core/internal/remote/texts"
)

// visitor is the device of a session whose agent opens pages.
type visitor struct {
	*Pages
	t *testing.T

	mu   sync.Mutex
	got  map[uint32]string
	ends map[uint32]string
	// held has Send wait, as when the device reads nothing.
	held chan struct{}
}

func visits(t *testing.T) *visitor {
	v := &visitor{t: t, got: map[uint32]string{}, ends: map[uint32]string{}}
	v.Pages = &Pages{
		Texts: &texts.Texts{},
		Send: func(ctx context.Context, stream uint32, data []byte) error {
			v.mu.Lock()
			defer v.mu.Unlock()
			v.got[stream] += string(data)
			if held := v.held; held != nil {
				v.mu.Unlock()
				defer v.mu.Lock()
				select {
				case <-held:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return nil
		},
		End: func(stream uint32, why *rpc.Error) {
			v.mu.Lock()
			defer v.mu.Unlock()
			if why == nil {
				v.ends[stream] += "end "
			} else {
				v.ends[stream] += why.Code + " "
			}
		},
		Log: func(_, text string) { t.Log(text) },
	}
	t.Cleanup(v.Close)
	return v
}

// grants is the agent host having the device open a page.
func (v *visitor) grants(session string, port any, beside ...any) {
	page := func(port any) any { return map[string]any{"host": "127.0.0.1", "port": port} }
	call := map[string]any{"sessionId": session, "forward": page(port)}
	if len(beside) > 0 {
		pages := []any{}
		for _, port := range beside {
			pages = append(pages, page(port))
		}
		call["forwards"] = pages
	}
	v.Observe(js.Value(js.Stringify(map[string]any{"type": "browser.call", "call": call})))
}

func (v *visitor) opens(stream uint32, session, host string, port int) {
	v.Open(stream, js.Value(js.Stringify(map[string]any{"type": "forward.open", "stream": stream, "sessionId": session, "host": host, "port": port})))
}

// ended is how the streams ended that the device heard of.
func (v *visitor) ended(stream uint32) string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return strings.TrimSpace(v.ends[stream])
}

func (v *visitor) received(stream uint32) string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.got[stream]
}

func (v *visitor) untilEnded(stream uint32, want string) {
	v.t.Helper()
	until(v.t, fmt.Sprintf("the end of %d", stream), func() bool { return len(v.ended(stream)) >= len(want) })
	if got := v.ended(stream); got != want {
		v.t.Errorf("%d ends with %q, not %q", stream, got, want)
	}
}

func TestOpensOnlyPagesOfTheAgent(t *testing.T) {
	v := visits(t)
	page, api, other := serve(t, echo), serve(t, echo), serve(t, echo)
	v.opens(1, "s1", "127.0.0.1", page)
	v.untilEnded(1, "forbidden")
	v.grants("s1", page, api, "no port", 0, 70_000)
	for stream, test := range map[uint32]struct {
		session, host string
		port          int
		opens         bool
	}{
		3:  {"s1", "127.0.0.1", page, true},
		5:  {"s1", "127.0.0.1", api, true},
		7:  {"s1", "127.0.0.1", other, false},
		9:  {"s2", "127.0.0.1", page, false},
		11: {"s1", "localhost", page, false}, // It was granted by another name.
		13: {"s1", "192.168.1.1", page, false},
		15: {"s1", "127.0.0.1", 0, false},
	} {
		v.opens(stream, test.session, test.host, test.port)
		if !test.opens {
			v.untilEnded(stream, "forbidden")
			continue
		}
		v.Bytes(stream, []byte("hello"))
		until(t, "the page", func() bool { return v.received(stream) == "hello" })
	}

	// Without a page of its own a call grants nothing beside it, and what is no call never does.
	for _, event := range []string{
		`{"type":"browser.call","call":{"sessionId":"s1","forward":{"host":"example.com","port":80},"forwards":[{"host":"127.0.0.1","port":%d}]}}`,
		`{"type":"browser.call","call":{"sessionId":5,"forward":{"host":"127.0.0.1","port":%d}}}`,
		`{"type":"browser.call","call":null,"port":%d}`,
		`{"type":"other","call":{"sessionId":"s1","forward":{"host":"127.0.0.1","port":%d}}}`,
	} {
		v.Observe(js.Value(fmt.Sprintf(event, other)))
	}
	v.opens(17, "s1", "127.0.0.1", other)
	v.untilEnded(17, "forbidden")

	beside := make([]any, mostBeside+1)
	for i := range beside {
		beside[i] = 1000 + i
	}
	beside[mostBeside] = other
	v.grants("s1", page, beside...)
	v.opens(19, "s1", "127.0.0.1", other)
	v.untilEnded(19, "forbidden")
}

func TestLeadsBothWaysAndEndsEachByItself(t *testing.T) {
	v := visits(t)
	port := serve(t, answerLast)
	v.grants("s", port)
	v.opens(1, "s", "127.0.0.1", port)
	all := strings.Repeat("0123456789", 100_000)
	for at := 0; at < len(all); at += 50_000 {
		if !v.Bytes(1, []byte(all[at:at+50_000])) {
			t.Fatal("the stream is unknown")
		}
	}
	v.CloseWrite(1)
	v.Bytes(1, []byte("more after the end"))
	v.untilEnded(1, "end")
	if got := v.received(1); got != "got: "+all {
		t.Errorf("gets %d bytes", len(got))
	}
	until(t, "the end", func() bool { return v.at(1) == nil })
	if v.Bytes(1, nil) || v.CloseWrite(1) || v.Cancel(1) || v.Bytes(3, nil) {
		t.Error("takes what is for no page")
	}
}

func TestSaysWhatHappenedToAPage(t *testing.T) {
	v := visits(t)
	nothing := free(t)
	resets := serve(t, func(conn *net.TCPConn) { conn.SetLinger(0); conn.Close() })
	v.grants("s", nothing, resets)
	v.opens(1, "s", "127.0.0.1", nothing)
	v.untilEnded(1, "unavailable")
	v.opens(3, "s", "127.0.0.1", resets)
	v.untilEnded(3, "unavailable")
}

func TestGivesUpAHalfThatSaysNothing(t *testing.T) {
	v := visits(t)
	v.Silence = 150 * time.Millisecond
	hold := make(chan struct{})
	waits := serve(t, func(conn *net.TCPConn) { conn.Write([]byte(".")); <-hold })
	ends := serve(t, func(conn *net.TCPConn) { conn.CloseWrite(); io.Copy(io.Discard, conn) })
	ticks := serve(t, func(conn *net.TCPConn) {
		for range 8 {
			time.Sleep(50 * time.Millisecond)
			conn.Write([]byte("."))
		}
		conn.Close()
	})
	defer close(hold)
	v.grants("s", waits, ends, ticks)
	v.opens(1, "s", "127.0.0.1", waits)
	v.opens(3, "s", "127.0.0.1", waits)
	v.opens(9, "s", "127.0.0.1", waits)
	v.CloseWrite(9) // Before it is connected.
	until(t, "the server", func() bool { return v.received(1) != "" })
	v.CloseWrite(1)
	v.untilEnded(1, "timeout")
	v.untilEnded(9, "timeout")

	v.opens(5, "s", "127.0.0.1", ends)
	v.untilEnded(5, "end")
	for range 8 { // The device still has something to say.
		time.Sleep(50 * time.Millisecond)
		v.Bytes(5, []byte("."))
	}
	if got := v.ended(5); got != "end" {
		t.Errorf("gives up a device that says something, with %q", got)
	}
	v.untilEnded(5, "end timeout")

	v.opens(7, "s", "127.0.0.1", ticks)
	v.CloseWrite(7)
	v.untilEnded(7, "end")

	if got := v.ended(3); got != "" || v.at(3) == nil {
		t.Errorf("a connection that neither side ended is over with %q", got)
	}
}

// The wait for a device that reads slowly is no silence of the server.
func TestWaitsForASlowDevice(t *testing.T) {
	v := visits(t)
	v.Silence = 100 * time.Millisecond
	v.held = make(chan struct{})
	sent := make(chan struct{})
	port := serve(t, func(conn *net.TCPConn) {
		conn.Write([]byte("one"))
		<-sent
		conn.Write([]byte("two"))
		conn.Close()
	})
	v.grants("s", port)
	v.opens(1, "s", "127.0.0.1", port)
	v.CloseWrite(1)
	until(t, "the first word", func() bool { return v.received(1) != "" })
	time.Sleep(3 * v.Silence)
	close(v.held)
	close(sent)
	v.untilEnded(1, "end")
	if got := v.received(1); got != "onetwo" {
		t.Errorf("gets %q", got)
	}
}

func TestGivesUpASlowServer(t *testing.T) {
	v := visits(t)
	hold := make(chan struct{})
	defer close(hold)
	port := serve(t, func(conn *net.TCPConn) { <-hold })
	v.grants("s", port)
	v.opens(1, "s", "127.0.0.1", port)
	part := make([]byte, 1<<20)
	for range 64 {
		v.Bytes(1, part)
	}
	v.untilEnded(1, "busy")
}

func TestOpensSomePagesAtOnce(t *testing.T) {
	v := visits(t)
	port := serve(t, echo)
	v.grants("s", port)
	for i := range uint32(mostPages) {
		v.opens(2*i+1, "s", "127.0.0.1", port)
	}
	v.opens(99, "s", "127.0.0.1", port)
	v.untilEnded(99, "busy")
	v.Cancel(1)
	v.opens(101, "s", "127.0.0.1", port)
	v.Bytes(101, []byte("hello"))
	until(t, "the page", func() bool { return v.received(101) == "hello" })

	// What was on its way is lost with a connection, so nothing is said of it on the next.
	gone := v.at(101)
	v.Drop()
	<-gone.ctx.Done()
	v.opens(103, "s", "127.0.0.1", port)
	v.Bytes(103, []byte("hello"))
	until(t, "the page", func() bool { return v.received(103) == "hello" })
	v.Close()
	v.grants("s", port)
	v.opens(105, "s", "127.0.0.1", port)
	if v.at(105) != nil || v.at(103) != nil {
		t.Error("a session that is over has pages")
	}
	time.Sleep(50 * time.Millisecond) // Nothing more is said of those that are over.
	v.mu.Lock()
	defer v.mu.Unlock()
	for stream, end := range v.ends {
		if stream != 99 {
			t.Errorf("says %q of %d", end, stream)
		}
	}
}
