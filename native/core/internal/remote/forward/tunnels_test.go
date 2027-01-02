package forward

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/devices"
	"github.com/kettuai/kettu/native/core/internal/remote/rpc"
)

// failure is the code and the text of an error.
func failure(err error) string {
	if failed, ok := err.(*rpc.Error); ok {
		return failed.Code + ": " + failed.Message
	}
	return fmt.Sprint(err)
}

// claimed is a connection with a server here that says it is with another address.
type claimed struct {
	*net.TCPConn
	address netip.Addr
}

func (c claimed) RemoteAddr() net.Addr {
	return net.TCPAddrFromAddrPort(netip.AddrPortFrom(c.address, 1))
}

// elsewhere has each connection go to a server here, as if that was where it was asked for. It tells
// the addresses.
func (b *bench) elsewhere(port int, claims string) *[]string {
	var dialed []string
	b.dial = func(ctx context.Context, addresses []netip.Addr, _ int) (socket, error) {
		dialed = append(dialed, fmt.Sprint(addresses))
		conn, err := dial(ctx, []netip.Addr{netip.MustParseAddr("127.0.0.1")}, port)
		if err != nil {
			return nil, err
		}
		if claims != "" {
			return claimed{conn, netip.MustParseAddr(claims)}, nil
		}
		return claimed{conn, addresses[0]}, nil
	}
	return &dialed
}

const (
	onlyLoopback = "forbidden: Only loopback hosts 127.0.0.1 and ::1 are allowed"
	onlyNearby   = "forbidden: Only loopback and private LAN (RFC1918/ULA) addresses are allowed"
	noHost       = "invalid_params: Forward target host is not a valid IP address or hostname"
	noPort       = "invalid_params: Forward target port must be an integer between 1 and 65535"
	elsewhere    = "forbidden: " + notAllowed
)

func TestRefusesWhatTheOwnerDoesNotAllow(t *testing.T) {
	b := start(t)
	secret := serve(t, func(conn *net.TCPConn) { conn.Write([]byte("secret")); conn.Close() })
	dialed := b.elsewhere(secret, "")
	for name, addresses := range map[string][]string{
		"here": {"127.0.0.1"}, "mapped": {"::ffff:127.0.0.1"}, "mixed": {"192.168.1.50", "127.0.0.1"},
		"metadata": {"169.254.169.254"}, "link": {"fe80::1%en0"}, "public": {"8.8.8.8"}, "any": {"0.0.0.0"}, "nobody": nil,
	} {
		b.names[name] = addresses
	}
	b.block(secret)
	blocked := fmt.Sprintf("forbidden: Target loopback port %d is blocked on this host", secret)
	all := func(want string, port any, hosts ...any) {
		t.Helper()
		for _, host := range hosts {
			_, err := b.open(host, port)
			if got := failure(err); got != want {
				t.Errorf("%v:%v fails with %q, not %q", host, port, got, want)
			}
		}
	}
	all(onlyLoopback, 3000, "192.168.1.10", "0.0.0.0", "::", "127.0.0.2", "localhost", "example.com", "[::1]", " 127.0.0.1", "here")
	all("invalid_params: Forward target host must be a non-empty loopback address", 3000, "", 5, nil)
	for _, port := range []any{0, -1, 65536, 3.14, "3000", nil} {
		all(noPort, port, "127.0.0.1")
	}
	all(blocked, secret, "127.0.0.1", "::1")
	_, err := b.ask(b.lane, "forward", nil)
	fails(t, err, "invalid_params: Forward target metadata must be an object with host and port")

	b.set(func(rules *Rules) { rules.Nearby = true })
	all(blocked, secret, "localhost", "localhost.", "sub.localhost", "127.0.0.2", "127.1", "0177.0.0.1", "0x7f000001", "2130706433",
		"::ffff:127.0.0.1", "::ffff:7f00:1", "0:0:0:0:0:0:0:1", "here", "mapped", "mixed")
	all(noHost, secret, "0.0.0.0", "0", "0.0.0.1", "::", "::ffff:0:0", "[::1]")
	all(onlyNearby, 80, "169.254.169.254", "fe80::1", "::ffff:169.254.169.254", "100.100.100.200", "8.8.8.8", "2606:4700:4700::1111")
	all(elsewhere, 80, "metadata", "link", "public", "any")
	all("unavailable: Could not connect to nobody:80", 80, "nobody")

	b.set(func(rules *Rules) { rules.On = false })
	all("forbidden: "+off, 80, "127.0.0.1", "", "nas.local")
	_, err = b.ask(b.lane, "ports", nil)
	fails(t, err, "forbidden: Loopback port discovery is disabled on this host")

	if len(*dialed) > 0 || len(b.Open()) > 0 {
		t.Errorf("connects with %v, and has %v", *dialed, b.Open())
	}
}

// What a name leads to, or a rule, can change until the connection is there.
func TestChecksAConnectionOnceItIsThere(t *testing.T) {
	b := start(t)
	b.set(func(rules *Rules) { rules.Nearby = true })
	gone := make(chan error, 1)
	secret := serve(t, func(conn *net.TCPConn) {
		data, err := io.ReadAll(conn)
		if len(data) > 0 {
			err = fmt.Errorf("the server got %q", data)
		}
		gone <- err
	})
	b.names["nas"] = []string{"192.168.1.50"}
	b.block(48766)
	for address, want := range map[string]string{
		"127.0.0.1": "Target loopback port 48766 is blocked on this host", "::ffff:127.0.0.1": "Target loopback port 48766 is blocked on this host",
		"169.254.169.254": notAllowed, "fe80::1%en0": notAllowed, "8.8.8.8": notAllowed, "0.0.0.0": notAllowed,
	} {
		b.elsewhere(secret, address)
		_, err := b.open("nas", 48766)
		fails(t, err, "forbidden: "+want)
		if err := <-gone; err != nil {
			t.Error(err)
		}
	}
	b.elsewhere(secret, "")
	inner := b.dial
	for want, change := range map[string]func(*Rules){
		offNearby: func(rules *Rules) { rules.Nearby = false },
		off:       func(rules *Rules) { rules.On = false },
	} {
		b.set(func(rules *Rules) { rules.On, rules.Nearby = true, true })
		b.dial = func(ctx context.Context, addresses []netip.Addr, port int) (socket, error) {
			defer b.set(change)
			return inner(ctx, addresses, port)
		}
		_, err := b.open("nas", 80)
		fails(t, err, "forbidden: "+want)
		if err := <-gone; err != nil {
			t.Error(err)
		}
	}
	if b.hosts() != "" {
		t.Errorf("has %s", b.hosts())
	}
}

func TestConnectsADeviceWithAServer(t *testing.T) {
	b := start(t)
	stream := b.opened("127.0.0.1", serve(t, answerLast))
	all := strings.Repeat("0123456789", 100_000)
	go func() {
		io.WriteString(stream, all)
		stream.CloseWrite()
	}()
	got, err := io.ReadAll(stream)
	if err != nil || string(got) != "got: "+all {
		t.Errorf("gets %d bytes, with %v", len(got), err)
	}
	until(t, "the end", func() bool { return b.hosts() == "" })
	b.mu.Lock()
	defer b.mu.Unlock()
	if fmt.Sprint(b.said) != "[1 0]" {
		t.Errorf("says there are %v", b.said)
	}
}

func TestKnowsConnectionsByHostAndNetwork(t *testing.T) {
	b := start(t)
	port := serve(t, echo)
	b.set(func(rules *Rules) { rules.Nearby = true })
	b.names["nas.local"] = []string{"fe80::1%en0", "192.168.1.50", "192.168.1.51"}
	b.names["me"] = []string{"127.0.0.1"}
	dialed := b.elsewhere(port, "")
	nas, ula := b.opened("nas.local", 5432), b.opened("fd00:0::1", 8080)
	me, local, short := b.opened("me", 3000), b.opened("localhost", 3000), b.opened("127.1", 3000)
	if got := fmt.Sprint(*dialed); got != "[[192.168.1.50 192.168.1.51] [fd00::1] [127.0.0.1] [::1 127.0.0.1] [127.0.0.1]]" {
		t.Errorf("connects with %s", got)
	}
	if got := b.hosts(); got != "127.0.0.1 fd00::1 localhost me nas.local" {
		t.Errorf("has %s", got)
	}
	b.set(func(rules *Rules) { rules.Nearby = false })
	b.DropNearby("LAN port forwarding disabled")
	for _, stream := range []io.Reader{nas, ula} {
		_, err := io.ReadAll(stream)
		fails(t, err, "unavailable: LAN port forwarding disabled")
	}
	for _, stream := range []io.ReadWriter{me, local, short} {
		talks(t, stream)
	}
	until(t, "the end", func() bool { return b.hosts() == "127.0.0.1 localhost me" })
}

func TestAnOwnerClosesConnections(t *testing.T) {
	b := start(t)
	port := serve(t, echo)
	other := b.connect(devices.Device{ID: "d2"})
	first := b.opened("127.0.0.1", port)
	second, err := b.ask(other, "forward", js.Value(fmt.Sprintf(`{"host":"127.0.0.1","port":%d}`, port)))
	if err != nil {
		t.Fatal(err)
	}
	open := b.Open()
	if len(open) != 2 || open[0].Name != "Laptop" || open[1].Name != "d2" || open[0].ID != "fwd-1" || open[1].ID != "fwd-2" ||
		open[0].Via != "direct" || open[0].Port != port || time.Since(time.UnixMilli(open[0].Opened)).Abs() > time.Minute {
		t.Errorf("has %v", open)
	}
	b.DropDevice("d1", "Device removed")
	_, err = io.ReadAll(first)
	fails(t, err, "unavailable: Device removed")
	talks(t, second)
	b.Drop("Closed by host owner")
	_, err = io.ReadAll(second)
	fails(t, err, "unavailable: Closed by host owner")

	b.Close("User forwards service stopped")
	_, err = b.open("127.0.0.1", port)
	fails(t, err, "forbidden: "+off)
	_, err = b.ask(b.lane, "ports", nil)
	fails(t, err, "forbidden: Loopback port discovery is disabled on this host")
}

// A server that does not answer is given up when the owner says so, and when it takes too long.
func TestGivesUpAServerThatDoesNotAnswer(t *testing.T) {
	b := start(t)
	b.Patience = 50 * time.Millisecond
	waits := make(chan struct{}, 1)
	b.dial = func(ctx context.Context, _ []netip.Addr, _ int) (socket, error) {
		waits <- struct{}{}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	_, err := b.open("127.0.0.1", 80)
	fails(t, err, "unavailable: Timed out connecting to 127.0.0.1:80")
	<-waits
	b.Patience = time.Minute
	go func() {
		<-waits
		b.Drop("Closed by host owner")
	}()
	_, err = b.open("127.0.0.1", 80)
	fails(t, err, "forbidden: Closed by host owner")
	b.dial = nil
	nothing := free(t)
	_, err = b.open("127.0.0.1", nothing)
	fails(t, err, fmt.Sprintf("unavailable: Nothing is listening on 127.0.0.1:%d", nothing))
	if b.hosts() != "" {
		t.Errorf("has %s", b.hosts())
	}
}

func TestADeviceHasSomeConnections(t *testing.T) {
	b := start(t)
	b.Most = 2
	port := serve(t, echo)
	first := b.opened("127.0.0.1", port)
	b.opened("127.0.0.1", port)
	_, err := b.open("127.0.0.1", port)
	fails(t, err, "busy: Device exceeded maximum concurrent forwards (2)")
	other := b.connect(devices.Device{ID: "d2"})
	if _, err := b.ask(other, "forward", js.Value(fmt.Sprintf(`{"host":"127.0.0.1","port":%d}`, port))); err != nil {
		t.Error(err)
	}
	first.Cancel(nil)
	until(t, "a place", func() bool { return len(b.Open()) == 2 })
	talks(t, b.opened("127.0.0.1", port))
}

func TestEndsAConnectionThatSaysNothing(t *testing.T) {
	b := start(t)
	b.Idle = 300 * time.Millisecond
	port := serve(t, echo)
	stream := b.opened("127.0.0.1", port)
	for range 6 {
		time.Sleep(100 * time.Millisecond)
		talks(t, stream)
	}
	_, err := io.ReadAll(stream)
	fails(t, err, "timeout: Forward tunnel closed due to inactivity")
	until(t, "the end", func() bool { return b.hosts() == "" })
	b.mu.Lock()
	defer b.mu.Unlock()
	if want := fmt.Sprintf("Closing idle forward tunnel 127.0.0.1:%d for device d1", port); len(b.logs) != 1 || b.logs[0] != want {
		t.Errorf("logs %q", b.logs)
	}
}

func TestTellsWhenAServerBreaksOff(t *testing.T) {
	b := start(t)
	stream := b.opened("127.0.0.1", serve(t, func(conn *net.TCPConn) {
		io.ReadFull(conn, make([]byte, 1))
		conn.SetLinger(0)
		conn.Close()
	}))
	stream.Write([]byte("?"))
	_, err := io.ReadAll(stream)
	fails(t, err, "unavailable: Loopback connection error (ECONNRESET)")
}

// Once a device gives a connection up, the server hears of it.
func TestEndsWithTheDevice(t *testing.T) {
	b := start(t)
	over := make(chan error, 1)
	stream := b.opened("127.0.0.1", serve(t, func(conn *net.TCPConn) {
		_, err := io.Copy(io.Discard, conn)
		over <- err
	}))
	stream.Cancel(nil)
	<-over
	until(t, "the end", func() bool { return b.hosts() == "" })

	// Also of a server that takes nothing any more.
	hold := make(chan struct{})
	defer close(hold)
	stream = b.opened("127.0.0.1", serve(t, func(*net.TCPConn) { <-hold }))
	go io.Copy(stream, strings.NewReader(strings.Repeat("?", 64<<20)))
	time.Sleep(100 * time.Millisecond)
	stream.Cancel(nil)
	until(t, "the end", func() bool { return b.hosts() == "" })
}

func TestTellsARefusalBeforeAnyOtherError(t *testing.T) {
	_, err := dial(t.Context(), []netip.Addr{netip.MustParseAddr("255.255.255.255"), netip.MustParseAddr("127.0.0.1"),
		netip.MustParseAddr("255.255.255.255")}, free(t))
	if !isRefused(err) {
		t.Error(err)
	}
}

func TestListsServers(t *testing.T) {
	b := start(t)
	b.block(48999)
	b.ports = []Port{
		{"127.0.0.1", 5173, ""}, {"127.0.0.1", 48999, "kettu"}, {"192.168.1.20", 8080, "nginx"}, {"127.0.0.1", 0, "none"},
		{"127.0.0.1", 5173, "/usr/local/bin/node vite --token=SECRET"}, {"::1", 3000, `python3\x20--secret`}, {"127.0.0.1", 3000, "other"},
		{"::1", 3000, "later"},
	}
	stream, err := b.ask(b.lane, "ports", nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(stream)
	want := `[{"host":"::1","port":3000,"process":"python3"},{"host":"127.0.0.1","port":3000,"process":"other"},{"host":"127.0.0.1","port":5173,"process":"node"}]`
	if err != nil || string(got) != want {
		t.Errorf("says %s, with %v", got, err)
	}
	b.Listening = func(context.Context) ([]Port, error) {
		b.set(func(rules *Rules) { rules.On = false })
		return b.ports, nil
	}
	_, err = b.ask(b.lane, "ports", nil)
	fails(t, err, "forbidden: Loopback port discovery is disabled on this host")
	b.Listening = func(context.Context) ([]Port, error) { return nil, nil }
	b.set(func(rules *Rules) { rules.On = true })
	if stream, err = b.ask(b.lane, "ports", nil); err != nil {
		t.Fatal(err)
	}
	if got, err := io.ReadAll(stream); err != nil || string(got) != "[]" {
		t.Errorf("says %s, with %v", got, err)
	}
}
