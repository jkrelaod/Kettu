package wire

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"

	"github.com/kettuai/kettu/native/core/internal/remote/noise"
	"github.com/kettuai/kettu/native/core/internal/remote/reach/reachtest"
)

func TestStream(t *testing.T) {
	near, far := net.Pipe()
	// The first bytes were taken off the connection before.
	a, b := Stream(near, near), Stream(far, strings.NewReader("\x00\x02hi\x00\x00"))
	for _, want := range []string{"hi", ""} {
		if got, err := b.Read(); err != nil || string(got) != want {
			t.Fatalf("got %q, %v", got, err)
		}
	}
	b = Stream(far, far)
	messages := [][]byte{[]byte("one"), bytes.Repeat([]byte{7}, noise.MaxMessage), {}, []byte("two")}
	go func() {
		for _, message := range messages {
			a.Write(message)
		}
		a.Close()
	}()
	for i, want := range messages {
		if got, err := b.Read(); err != nil || !bytes.Equal(got, want) {
			t.Fatalf("message %d: %d bytes, %v", i, len(got), err)
		}
	}
	if _, err := b.Read(); err == nil {
		t.Error("it goes on after the end")
	}
	if Stream(near, near).Write(make([]byte, noise.MaxMessage+1)) == nil {
		t.Error("a message of any length is taken")
	}
}

// pair is a Socket, and the WebSocket at its other end.
func pair(t *testing.T, relayed bool) (*Socket, *websocket.Conn) {
	came := make(chan *websocket.Conn, 1)
	over := make(chan struct{})
	net := reachtest.Net(func(string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				t.Error(err)
			}
			conn.SetReadLimit(1 << 20)
			came <- conn
			<-over
		})
	})
	conn, err := net.Open(t.Context(), "ws://relay.test/", "")
	if err != nil {
		t.Fatal(err)
	}
	other := <-came
	t.Cleanup(func() {
		conn.CloseNow()
		other.CloseNow()
		close(over)
	})
	return WebSocket(conn, relayed), other
}

func TestWebSocket(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		for _, relayed := range []bool{true, false} {
			s, other := pair(t, relayed)
			long := bytes.Repeat([]byte{7}, noise.MaxMessage)
			go func() {
				other.Write(ctx, websocket.MessageBinary, long)
				other.Write(ctx, websocket.MessageText, []byte("the relay's own"))
				other.Write(ctx, websocket.MessageBinary, []byte("next"))
			}()
			if got, err := s.Read(); err != nil || !bytes.Equal(got, long) {
				t.Fatalf("%d bytes, %v", len(got), err)
			}
			got, err := s.Read()
			if relayed && (err != nil || string(got) != "next") {
				t.Errorf("after text: %q, %v", got, err)
			}
			if !relayed {
				if err == nil {
					t.Error("text is taken where there is no relay")
				}
				if _, _, err := other.Read(ctx); websocket.CloseStatus(err) != websocket.StatusUnsupportedData {
					t.Error("it ended with", err)
				}
			}
		}
	})
}

func TestCloses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, other := pair(t, true)
		go s.Write([]byte("last"))
		synctest.Wait()
		s.Close()
		if _, got, err := other.Read(context.Background()); string(got) != "last" {
			t.Errorf("the last message is %q, %v", got, err)
		}
		if _, _, err := other.Read(context.Background()); websocket.CloseStatus(err) != websocket.StatusNormalClosure {
			t.Error("it ended with", err)
		}
		if s.Write([]byte("more")) == nil {
			t.Error("it writes after the close")
		}

		// A write that the other side does not take ends soon after the close.
		s, _ = pair(t, true)
		ended := make(chan error, 1)
		go func() { ended <- s.Write(make([]byte, noise.MaxMessage)) }()
		synctest.Wait()
		began := time.Now()
		s.Close()
		if err := <-ended; err == nil || time.Since(began) > 2*goodbye {
			t.Error("the write ended after", time.Since(began), "with", err)
		}
	})
}
