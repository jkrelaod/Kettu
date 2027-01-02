package direct

import (
	"errors"
	"io"
	"net"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kettuai/kettu/native/core/internal/remote/protocol"
	"github.com/kettuai/kettu/native/core/internal/remote/server"
	"github.com/kettuai/kettu/native/core/internal/remote/wire"
)

// computer is a Listener on a computer whose networks are the test's.
type computer struct {
	*Listener
	t *testing.T

	mu       sync.Mutex
	networks []Interface
	// open are the ports by their addresses, and taken those that another program has.
	open    map[string]*door
	taken   map[string]bool
	refused int
	served  []served
	told    []protocol.Address
	logs    []string
	web     browsersOf
}

type served struct {
	server.Transport
	from server.Origin
}

// browsersOf has the connections of browsers.
type browsersOf struct {
	mu    sync.Mutex
	conns []net.Conn
}

func (b *browsersOf) Take(conn net.Conn, left func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.conns = append(b.conns, conn)
}

func (b *browsersOf) CloseAll() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, conn := range b.conns {
		conn.Close()
	}
	b.conns = nil
}

// door is a port that is open.
type door struct {
	of    *computer
	at    string
	conns chan net.Conn
	once  sync.Once
	shut  chan struct{}
}

func (d *door) Accept() (net.Conn, error) {
	select {
	case conn := <-d.conns:
		return conn, nil
	case <-d.shut:
		return nil, net.ErrClosed
	}
}

func (d *door) Close() error {
	d.once.Do(func() {
		close(d.shut)
		d.of.mu.Lock()
		defer d.of.mu.Unlock()
		delete(d.of.open, d.at)
	})
	return nil
}

func (d *door) Addr() net.Addr {
	return net.TCPAddrFromAddrPort(netip.MustParseAddrPort("127.0.0.1:47100"))
}

// from is a connection from an address.
type from struct {
	net.Conn
	address netip.Addr
}

func (f from) RemoteAddr() net.Addr {
	return net.TCPAddrFromAddrPort(netip.AddrPortFrom(f.address, 5000))
}

func start(t *testing.T, settings Settings) *computer {
	c := &computer{t: t, open: map[string]*door{}, taken: map[string]bool{}, networks: []Interface{network("en0", "192.168.1.5")}}
	c.Listener = New(Options{
		Serve: func(transport server.Transport, from server.Origin) {
			c.mu.Lock()
			c.served = append(c.served, served{transport, from})
			c.mu.Unlock()
			for {
				if _, err := transport.Read(); err != nil {
					transport.Close()
					return
				}
			}
		},
		Refused:   func() { c.mu.Lock(); c.refused++; c.mu.Unlock() },
		Web:       &c.web,
		Addresses: func(addresses []protocol.Address) { c.mu.Lock(); c.told = addresses; c.mu.Unlock() },
		Changed:   func() { c.Status() }, // It may ask.
		Log:       func(_, text string) { c.mu.Lock(); c.logs = append(c.logs, text); c.mu.Unlock() },
		Listen: func(_, address string) (net.Listener, error) {
			c.mu.Lock()
			defer c.mu.Unlock()
			if c.taken[address] || c.open[address] != nil {
				return nil, &net.OpError{Op: "listen", Err: errInUse}
			}
			d := &door{of: c, at: address, conns: make(chan net.Conn), shut: make(chan struct{})}
			c.open[address] = d
			return d, nil
		},
		Interfaces: func() ([]Interface, error) { c.mu.Lock(); defer c.mu.Unlock(); return c.networks, nil },
	})
	c.Set(settings)
	synctest.Wait()
	return c
}

// dial connects from an address and says something.
func (c *computer) dial(at, address, says string) net.Conn {
	c.t.Helper()
	c.mu.Lock()
	d := c.open[at]
	c.mu.Unlock()
	if d == nil {
		c.t.Fatalf("nothing listens on %s", at)
	}
	near, far := net.Pipe()
	d.conns <- from{far, netip.MustParseAddr(address)}
	if says != "" {
		near.Write([]byte(says))
	}
	synctest.Wait()
	return near
}

func (c *computer) doors() (at []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for address := range c.open {
		at = append(at, address)
	}
	slices.Sort(at)
	return at
}

// isOver tells whether the other side closed a connection.
func isOver(conn net.Conn) bool {
	conn.SetReadDeadline(time.Now().Add(time.Millisecond))
	_, err := conn.Read(make([]byte, 1))
	return errors.Is(err, io.EOF)
}

const everywhere = ":47100"

var usual = Settings{Enabled: true, Port: 47100, Web: true, Everywhere: true}

func TestTellsDevicesFromBrowsers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := start(t, usual)
		near, far := c.dial(everywhere, "192.168.1.9", "\x00\x01a"), c.dial(everywhere, "203.0.113.5", "\x00\x01b")
		if len(c.served) != 2 || c.served[0].from != (server.Origin{Path: server.Path{Via: server.Nearby}, Address: "192.168.1.9"}) ||
			c.served[1].from.Path.Via != server.Direct {
			t.Fatalf("serves %+v", c.served)
		}
		browser := c.dial(everywhere, "192.168.1.9", "")
		go browser.Write([]byte("GET /"))
		synctest.Wait()
		if len(c.web.conns) != 1 {
			t.Fatal("no browser is taken")
		}
		got := make([]byte, 5)
		if io.ReadFull(c.web.conns[0], got); string(got) != "GET /" {
			t.Errorf("the browser asks %q", got)
		}
		without := usual
		without.Web = false
		c.Set(without)
		if synctest.Wait(); !isOver(browser) || isOver(near) || !isOver(c.dial(everywhere, "192.168.1.9", "G")) {
			t.Error("browsers are served no more, and devices go on")
		}
		c.Stop()
		if synctest.Wait(); isOver(far) || len(c.doors()) != 0 {
			t.Error("devices go on, and nothing listens")
		}
		near.Close()
		far.Close()
	})
}

func TestEndsAllOnceItIsOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := start(t, usual)
		if want := []protocol.Address{{Host: "192.168.1.5", Port: 47100}}; c.Status().State != listening || !reflect.DeepEqual(c.told, want) {
			t.Fatalf("is %+v, and told %v", c.Status(), c.told)
		}
		device, quiet := c.dial(everywhere, "192.168.1.9", "\x00"), c.dial(everywhere, "192.168.1.9", "")
		c.Set(Settings{})
		if synctest.Wait(); !isOver(device) || !isOver(quiet) || !reflect.DeepEqual(c.Status(), Status{State: off}) || len(c.told) != 0 {
			t.Errorf("is %+v", c.Status())
		}
	})
}

func TestConnectionsThatSayNothingEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := start(t, usual)
		var quiet []net.Conn
		for range silentEach {
			quiet = append(quiet, c.dial(everywhere, "203.0.113.5", ""))
		}
		if !isOver(c.dial(everywhere, "203.0.113.5", "")) || c.refused != 1 {
			t.Error("one source holds more than its part")
		}
		if other := c.dial(everywhere, "203.0.113.6", ""); isOver(other) {
			t.Error("one source keeps another out")
		}
		if time.Sleep(firstFor - time.Second); isOver(quiet[0]) {
			t.Error("is over too early")
		}
		if time.Sleep(2 * time.Second); !isOver(quiet[0]) {
			t.Error("waits for ever")
		}
		c.Stop()
	})
}

func TestTriesAPortInUseAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := start(t, Settings{})
		c.taken[everywhere] = true
		c.Set(usual)
		if got := c.Status(); got.State != failed || got.Reason != inUse || got.Port != 47100 {
			t.Fatalf("is %+v", got)
		}
		time.Sleep(3 * time.Second)
		c.mu.Lock()
		c.taken[everywhere] = false
		c.mu.Unlock()
		if time.Sleep(time.Second); c.Status().State != listening || len(c.logs) != 1 {
			t.Errorf("is %+v after %q", c.Status(), c.logs)
		}
		c.Stop()
	})
}

func TestFollowsThePickedAddresses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		picked := Settings{Enabled: true, Port: 47100, Picked: []Target{{Interface: "utun4"}, {Address: netip.MustParseAddr("192.168.1.5")}},
			Own: []protocol.Address{{Host: "studio.example.net", Port: 47100}, {Host: "127.0.0.1", Port: 47100}}}
		c := start(t, picked)
		want := Status{State: listening, Port: 47100, On: []string{"192.168.1.5"}, Unavailable: []Unavailable{{"utun4", missing}},
			Addresses: []protocol.Address{{Host: "studio.example.net", Port: 47100}, {Host: "192.168.1.5", Port: 47100}}}
		if got := c.Status(); !reflect.DeepEqual(got, want) || !reflect.DeepEqual(c.doors(), []string{"192.168.1.5:47100"}) {
			t.Fatalf("is %+v at %q", got, c.doors())
		}
		device := c.dial("192.168.1.5:47100", "192.168.1.9", "\x00")
		c.mu.Lock()
		c.networks = []Interface{network("utun4", "100.64.0.1")}
		c.mu.Unlock()
		if time.Sleep(lookPicked + time.Second); !reflect.DeepEqual(c.doors(), []string{"100.64.0.1:47100"}) || isOver(device) {
			t.Errorf("listens on %q", c.doors())
		}
		c.mu.Lock()
		c.networks = nil
		c.mu.Unlock()
		if time.Sleep(lookPicked + time.Second); len(c.doors()) != 0 || c.Status().State != failed || c.Status().Reason != missing {
			t.Errorf("is %+v at %q", c.Status(), c.doors())
		}
		c.Stop()
		device.Close()
	})
}

// The last words of this side arrive over a real socket though the other side goes on talking, where a
// plain close would have the system drop them.
func TestLastWordsArrive(t *testing.T) {
	over := make(chan struct{})
	s := ListenSSH(0, func(transport server.Transport, from server.Origin) {
		defer close(over)
		if from.Path.Via != server.SSH {
			t.Errorf("came by %s", from.Path.Via)
		}
		transport.Read()
		transport.Write([]byte("removed"))
		transport.Close()
		if _, err := transport.Read(); err == nil {
			t.Error("reads on after the end")
		}
	}, func(_, text string) { t.Error(text) })
	defer s.Stop()
	conn, err := net.Dial("tcp4", s.listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	device := wire.Stream(conn, conn)
	for range 50 {
		if err := device.Write([]byte(strings.Repeat("x", 1000))); err != nil {
			t.Fatal(err)
		}
	}
	<-over
	for range 50 {
		if err := device.Write([]byte(strings.Repeat("x", 1000))); err != nil {
			t.Fatal("the connection broke: ", err)
		}
	}
	if got, err := device.Read(); string(got) != "removed" {
		t.Errorf("hears %q, %v", got, err)
	}
}
