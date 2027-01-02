package forward

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/channel"
	"github.com/kettuai/kettu/native/core/internal/remote/devices"
	"github.com/kettuai/kettu/native/core/internal/remote/lane"
)

// serve is a server on the loopback of this computer that does the same for each connection.
func serve(t *testing.T, do func(*net.TCPConn)) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var open []net.Conn
	t.Cleanup(func() {
		listener.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, conn := range open {
			conn.Close()
		}
	})
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			open = append(open, conn)
			mu.Unlock()
			go do(conn.(*net.TCPConn))
		}
	}()
	return listener.Addr().(*net.TCPAddr).Port
}

// echo sends back what comes, and ends when that does.
func echo(conn *net.TCPConn) {
	io.Copy(conn, conn)
	conn.CloseWrite()
}

// answerLast sends back what came once it ended.
func answerLast(conn *net.TCPConn) {
	all, _ := io.ReadAll(conn)
	conn.Write(append([]byte("got: "), all...))
	conn.Close()
}

// free is a port where nothing listens.
func free(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port
}

func until(t *testing.T, what string, is func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !is(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("waited too long for " + what)
		}
	}
}

// bench has Tunnels, and the lane of a device that uses them.
type bench struct {
	*Tunnels
	t    *testing.T
	lane *lane.Mux

	mu    sync.Mutex
	rules Rules
	names map[string][]string
	ports []Port
	logs  []string
	// said are the counts of connections that Changed was told.
	said []int
}

func start(t *testing.T) *bench {
	t.Helper()
	b := &bench{t: t, rules: Rules{On: true}, names: map[string][]string{}}
	blocked := 0
	b.rules.Blocked = func(port int) bool { return port == blocked }
	b.Tunnels = &Tunnels{
		Rules:   func() Rules { b.mu.Lock(); defer b.mu.Unlock(); return b.rules },
		Changed: func(open []Tunnel) { b.mu.Lock(); defer b.mu.Unlock(); b.said = append(b.said, len(open)) },
		Log:     func(_, text string) { b.mu.Lock(); defer b.mu.Unlock(); b.logs = append(b.logs, text) },
		LookUp: func(_ context.Context, name string) (found []netip.Addr, err error) {
			for _, text := range b.names[name] {
				found = append(found, netip.MustParseAddr(text))
			}
			return found, nil
		},
		Listening: func(context.Context) ([]Port, error) { return b.ports, nil },
	}
	b.lane = b.connect(devices.Device{ID: "d1", Name: "Laptop"})
	return b
}

func (b *bench) set(change func(*Rules)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	change(&b.rules)
}

func (b *bench) block(port int) {
	b.set(func(rules *Rules) { rules.Blocked = func(other int) bool { return other == port } })
}

// connect is the lane of a device, as the device has it.
func (b *bench) connect(device devices.Device) *lane.Mux {
	up, down := make(pipe, 4096), make(pipe, 4096)
	ours := lane.New(lane.Options{Channel: up, Initiator: true})
	theirs := lane.New(lane.Options{Channel: down, Incoming: func(asked *lane.Incoming) {
		if asked.Target.Service == "ports" {
			b.List(asked)
		} else {
			b.Serve(asked, device, "direct")
		}
	}})
	done := make(chan struct{})
	carry := func(from pipe, to *lane.Mux) {
		for {
			select {
			case message := <-from:
				to.Handle(message)
			case <-done:
				return
			}
		}
	}
	go carry(up, theirs)
	go carry(down, ours)
	b.t.Cleanup(func() {
		ours.Close(nil)
		theirs.Close(nil)
		close(done)
	})
	return ours
}

// pipe is one direction of a connection.
type pipe chan channel.Message

func (p pipe) SendText(value []byte, _ channel.Priority) error {
	p <- channel.Message{Text: bytes.Clone(value)}
	return nil
}

func (p pipe) SendBytes(stream uint32, data []byte) error {
	p <- channel.Message{Stream: stream, Data: bytes.Clone(data)}
	return nil
}

func (b *bench) ask(on *lane.Mux, service string, meta js.Value) (*lane.Stream, error) {
	return on.Open(b.t.Context(), lane.Target{Kind: "core", Service: service}, meta)
}

// open asks for a connection with a host and a port.
func (b *bench) open(host any, port any) (*lane.Stream, error) {
	return b.ask(b.lane, "forward", js.Value(js.Stringify(map[string]any{"host": host, "port": port})))
}

func (b *bench) opened(host string, port int) *lane.Stream {
	b.t.Helper()
	stream, err := b.open(host, port)
	if err != nil {
		b.t.Fatal(err)
	}
	return stream
}

// hosts are those of the connections now.
func (b *bench) hosts() string {
	var hosts []string
	for _, open := range b.Open() {
		hosts = append(hosts, open.Host)
	}
	slices.Sort(hosts)
	return strings.Join(hosts, " ")
}

// talks sends a word to an echo and waits for it.
func talks(t *testing.T, stream io.ReadWriter) {
	t.Helper()
	if _, err := stream.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 4)
	if _, err := io.ReadFull(stream, got); err != nil || string(got) != "ping" {
		t.Fatalf("says %q, with %v", got, err)
	}
}

// fails compares an error with its code and text.
func fails(t *testing.T, err error, want string) {
	t.Helper()
	if got := failure(err); got != want {
		t.Errorf("fails with %q, not %q", got, want)
	}
}
