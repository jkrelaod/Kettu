package direct

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/netip"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/kettuai/kettu/native/core/internal/remote/later"
	"github.com/kettuai/kettu/native/core/internal/remote/protocol"
	"github.com/kettuai/kettu/native/core/internal/remote/server"
	"github.com/kettuai/kettu/native/core/internal/remote/state"
	"github.com/kettuai/kettu/native/core/internal/remote/wire"
)

const (
	// lookEvery is how often the networks are looked at, as when the computer joins another one, and
	// lookPicked how often while the owner picked where to listen.
	lookEvery  = 30 * time.Second
	lookPicked = 5 * time.Second
	// firstFor is how long a connection has for its first byte.
	firstFor = 10 * time.Second

	// Connections that said nothing yet, in all and of one source, and those of browsers.
	silent       = 64
	silentEach   = 8
	browsers     = 64
	browsersEach = 12
)

// inUseAgain are the waits before a port that another program has is tried again, as after an update when
// the program before still has it.
var inUseAgain = []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second}

// Options are what a Listener works with. Its functions are called without a lock, so that they may ask
// the Listener anything.
type Options struct {
	// Serve has the connection of a device, and returns once it is over.
	Serve func(transport server.Transport, from server.Origin)
	// Refused counts a connection that was turned away.
	Refused func()
	// Web has the connections of browsers, nil where there is nothing for them.
	Web Web
	// Addresses is told where devices may connect, and Changed is called when Status gives something else.
	Addresses func(addresses []protocol.Address)
	Changed   func()
	Log       state.Log

	// Listen opens a port and Interfaces gives the networks; nil for those of this computer.
	Listen     func(network, address string) (net.Listener, error)
	Interfaces func() ([]Interface, error)
}

// Web answers browsers.
type Web interface {
	// Take has a connection whose first byte was of a request. left is called once it is none of a
	// browser's requests any more, because it is over or became a device's.
	Take(conn net.Conn, left func())
	// CloseAll ends those that Take has, but for devices.
	CloseAll()
}

// Status is where the Listener listens.
type Status struct {
	// State is off, listening or failed.
	State string `json:"state"`
	Port  int    `json:"port,omitzero"`
	// Addresses are what devices are told, those of the owner first.
	Addresses []protocol.Address `json:"addresses,omitzero"`
	// On are the addresses listened on when the owner picked some.
	On     []string `json:"on,omitzero"`
	Reason string   `json:"reason,omitzero"`
	// Unavailable are those picked that are not listened on.
	Unavailable []Unavailable `json:"unavailable,omitzero"`
}

const (
	off       = "off"
	listening = "listening"
	failed    = "failed"
)

// Unavailable is a target and why it is not listened on.
type Unavailable struct {
	Target string `json:"target"`
	Reason string `json:"reason"`
}

// Why an address is not listened on.
const (
	inUse      = "port_in_use"
	notAllowed = "not_permitted"
	missing    = "address_missing"
	other      = "other"
)

func reasonOf(err error) string {
	switch {
	case errors.Is(err, errInUse):
		return inUse
	case errors.Is(err, errNotAllowed), errors.Is(err, fs.ErrPermission):
		return notAllowed
	case errors.Is(err, errMissing): // Gone since the networks were read, or still being checked.
		return missing
	}
	return other
}

// cause is an error without the address it happened at.
func cause(err error) error {
	if operation, ok := errors.AsType[*net.OpError](err); ok {
		return operation.Err
	}
	return err
}

// socket is a port open at an address, which is none where it is open at all of them.
type socket struct {
	net.Listener
	at netip.Addr
}

// Listener takes the connections, where and as the settings say.
type Listener struct {
	Options
	limits           *limits
	silent, browsers *slots

	mu       later.Mutex
	settings Settings
	on       []socket
	// port is the one that is open, which is another than that of the settings only where that is 0.
	port        int
	unavailable []Unavailable
	failure     string
	status      Status
	timer       *time.Timer
	// tries counts how often a port was in use, of inUseAgain.
	tries   int
	stopped bool

	// all are the connections, and waiting those that said nothing yet.
	all, waiting conns
}

// New is a Listener that listens once it has settings.
func New(options Options) *Listener {
	if options.Listen == nil {
		options.Listen = listen
	}
	if options.Interfaces == nil {
		options.Interfaces = Interfaces
	}
	return &Listener{Options: options, limits: newLimits(), silent: newSlots(silent, silentEach),
		browsers: newSlots(browsers, browsersEach), status: Status{State: off}}
}

func listen(network, address string) (net.Listener, error) {
	// A device that left the network without a word is noticed within two minutes.
	config := net.ListenConfig{KeepAliveConfig: net.KeepAliveConfig{Enable: true, Idle: 30 * time.Second, Interval: 15 * time.Second, Count: 5}}
	return config.Listen(context.Background(), network, address)
}

// Admit lets a handshake begin that came another way than through a channel's first byte.
func (l *Listener) Admit(address netip.Addr) (over func(), ok bool) { return l.limits.admit(address) }

// Status is where it listens now.
func (l *Listener) Status() Status {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.status
}

// Set has the settings followed. Connections go on, but when there are to be none at all.
func (l *Listener) Set(settings Settings) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.stopped {
		return
	}
	before := l.settings
	l.settings, l.tries = settings, 0
	if !settings.Enabled {
		l.shut()
		l.mu.Then(l.all.close)
		l.report()
		return
	}
	if before.Web && !settings.Web && l.Web != nil {
		l.mu.Then(l.Web.CloseAll)
	}
	if before.Port != settings.Port || before.Everywhere != settings.Everywhere || !slices.Equal(before.Picked, settings.Picked) || len(l.on) == 0 {
		l.shut()
	}
	l.open()
}

// Check looks at the networks now, as after the computer slept.
func (l *Listener) Check() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.stopped && l.settings.Enabled {
		l.open()
	}
}

// Stop takes no more connections, and ends those of browsers. Those of devices go on until the server ends
// them with a reason.
func (l *Listener) Stop() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.stopped = true
	l.shut()
}

// shut closes the port, and the connections that are of no device.
func (l *Listener) shut() {
	if l.timer != nil {
		l.timer.Stop()
	}
	for _, s := range l.on {
		s.Close()
	}
	l.on, l.port, l.failure, l.unavailable = nil, 0, "", nil
	l.mu.Then(l.waiting.close)
	if l.Web != nil {
		l.mu.Then(l.Web.CloseAll)
	}
}

// open opens the port at each address where it is to be and is not, and closes it at the others. An
// address the owner picked and the computer does not have now is left out and named: it never becomes all
// of them.
func (l *Listener) open() {
	interfaces, err := l.Interfaces()
	if err != nil {
		l.Log("warn", "Could not read the network interfaces: "+err.Error())
		if len(l.on) > 0 {
			l.again()
			return
		}
	}
	wanted := []netip.Addr{{}}
	var unavailable []Unavailable
	if !l.settings.Everywhere {
		var none []Target
		wanted, none = choose(l.settings.Picked, interfaces)
		for _, target := range none {
			unavailable = append(unavailable, Unavailable{target.String(), missing})
		}
	}
	l.on = slices.DeleteFunc(l.on, func(s socket) bool {
		gone := !slices.Contains(wanted, s.at)
		if gone {
			s.Close()
		}
		return gone
	})
	port := max(l.port, l.settings.Port)
	for _, at := range wanted {
		if slices.ContainsFunc(l.on, func(s socket) bool { return s.at == at }) {
			continue
		}
		network, host := "tcp", ""
		if at.IsValid() {
			if network, host = "tcp4", at.String(); at.Is6() {
				network = "tcp6"
			}
		}
		listener, err := l.Listen(network, net.JoinHostPort(host, fmt.Sprint(port)))
		if err != nil {
			problem := Unavailable{host, reasonOf(err)}
			// It is tried again and again, so each problem is logged once.
			if !slices.Contains(l.unavailable, problem) {
				where := ""
				if at.IsValid() {
					where = " at a picked address"
				}
				l.Log("warn", fmt.Sprintf("Direct connections cannot listen on port %d%s: %v", port, where, cause(err)))
			}
			unavailable = append(unavailable, problem)
			continue
		}
		if address, ok := listener.Addr().(*net.TCPAddr); ok {
			port = address.Port
		}
		l.port = port
		s := socket{listener, at}
		l.on = append(l.on, s)
		go accept(listener, l.Log, l.take)
	}
	l.unavailable, l.failure = unavailable, ""
	if len(l.on) == 0 {
		l.failure = missing
		if at := slices.IndexFunc(unavailable, func(u Unavailable) bool { return u.Reason != missing }); at >= 0 {
			l.failure = unavailable[at].Reason
		}
	}
	l.again()
	l.tell(interfaces)
}

// again has open called once there may be something new.
func (l *Listener) again() {
	wait := lookEvery
	if !l.settings.Everywhere {
		wait = lookPicked
	} else if l.failure == notAllowed {
		return // Nothing but another setting helps.
	}
	if slices.ContainsFunc(l.unavailable, func(u Unavailable) bool { return u.Reason == inUse }) {
		if l.tries < len(inUseAgain) {
			wait = min(wait, inUseAgain[l.tries])
			l.tries++
		}
	} else {
		l.tries = 0
	}
	if l.timer != nil {
		l.timer.Stop()
	}
	l.timer = time.AfterFunc(wait, l.Check)
}

// report is for when nothing is listened on any more.
func (l *Listener) report() { l.tell(nil) }

func (l *Listener) tell(interfaces []Interface) {
	status := Status{State: off}
	picked := !l.settings.Everywhere
	switch {
	case len(l.on) > 0:
		status = Status{State: listening, Port: l.port}
		var on []netip.Addr
		if picked {
			for _, s := range l.on {
				on = append(on, s.at)
				status.On = append(status.On, s.at.String())
			}
			heard := make([]Interface, 0, len(interfaces))
			for _, i := range interfaces {
				i.Addresses = slices.DeleteFunc(slices.Clone(i.Addresses), func(a netip.Addr) bool { return !slices.Contains(on, a) })
				heard = append(heard, i)
			}
			status.Addresses = find(heard, l.port)
		} else {
			status.Addresses = find(interfaces, l.port)
		}
		status.Addresses = slices.DeleteFunc(once(slices.Concat(l.settings.Own, status.Addresses)), func(a protocol.Address) bool {
			return picked && unheard(a, interfaces, on, l.port)
		})
		if status.Addresses == nil {
			status.Addresses = []protocol.Address{}
		}
	case l.failure != "":
		status = Status{State: failed, Port: l.settings.Port, Reason: l.failure}
	}
	if picked && status.State != off {
		status.Unavailable = l.unavailable
	}
	if reflect.DeepEqual(status, l.status) {
		return
	}
	l.status = status
	l.mu.Then(func() {
		l.Addresses(status.Addresses)
		l.Changed()
	})
}

// accept has each connection taken in a goroutine of its own, until the listener is closed.
func accept(listener net.Listener, log state.Log, take func(net.Conn)) {
	var wait time.Duration
	for {
		conn, err := listener.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			// As when too many files are open.
			wait = min(max(5*time.Millisecond, 2*wait), time.Second)
			log("warn", "Cannot take a connection: "+err.Error())
			time.Sleep(wait)
			continue
		}
		wait = 0
		go take(conn)
	}
}

// take finds out who connected. The first byte tells: a device's first message follows its length, which
// is about a hundred and so begins with a 0, while a browser's request begins with a capital letter.
func (l *Listener) take(conn net.Conn) {
	address := addressOf(conn)
	source := sourceOf(address)
	l.all.add(conn)
	l.waiting.add(conn)
	over := func() {
		conn.Close()
		l.all.remove(conn)
	}
	first := make([]byte, 1)
	heard := false
	if l.silent.take(source) {
		conn.SetReadDeadline(time.Now().Add(firstFor))
		_, err := io.ReadFull(conn, first)
		conn.SetReadDeadline(time.Time{})
		heard = err == nil
		l.silent.give(source)
	} else {
		l.Refused()
	}
	l.waiting.remove(conn)
	here, web := l.takes()
	switch {
	case !heard || !here:
		over()
	case first[0] >= 'A' && first[0] <= 'Z':
		if !web || !l.browsers.take(source) {
			over()
			return
		}
		l.Web.Take(&begun{Conn: conn, first: first, over: sync.OnceFunc(func() { l.all.remove(conn) })},
			sync.OnceFunc(func() { l.browsers.give(source) }))
		if _, web := l.takes(); !web {
			l.Web.CloseAll() // It was switched off just before this one was taken.
		}
	default:
		settled, ok := l.limits.admit(address)
		if !ok {
			over()
			l.Refused()
			return
		}
		defer l.all.remove(conn) // The server closes it.
		via := server.Direct
		if near := address.Unmap(); near.IsLoopback() || near.IsPrivate() || near.IsLinkLocalUnicast() {
			via = server.Nearby
		}
		l.Serve(Settling(wire.Stream(conn, io.MultiReader(bytes.NewReader(first), conn)), settled),
			server.Origin{Path: server.Path{Via: via}, Address: address.String()})
	}
}

// takes tells whether connections are taken now, and whether those of browsers are.
func (l *Listener) takes() (any, web bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	any = !l.stopped && l.settings.Enabled
	return any, any && l.settings.Web && l.Web != nil
}

func addressOf(conn net.Conn) netip.Addr {
	if address, ok := conn.RemoteAddr().(*net.TCPAddr); ok {
		return address.AddrPort().Addr()
	}
	return netip.Addr{}
}

// Settling is a transport whose handshake is over with the host's first message, or with its end.
func Settling(transport server.Transport, settled func()) server.Transport {
	return &settling{transport, settled}
}

type settling struct {
	server.Transport
	settled func()
}

func (s *settling) Write(message []byte) error {
	s.settled()
	return s.Transport.Write(message)
}

func (s *settling) Close() error {
	s.settled()
	return s.Transport.Close()
}

// begun is a connection whose first byte was read.
type begun struct {
	net.Conn
	first []byte
	over  func()
}

func (b *begun) Read(into []byte) (int, error) {
	if len(b.first) > 0 {
		n := copy(into, b.first)
		b.first = b.first[n:]
		return n, nil
	}
	return b.Conn.Read(into)
}

// ReadFrom has the system send a file by itself where it can.
func (b *begun) ReadFrom(from io.Reader) (int64, error) { return io.Copy(b.Conn, from) }

func (b *begun) Close() error {
	b.over()
	return b.Conn.Close()
}

// conns are connections that may have to end together.
type conns struct {
	mu  sync.Mutex
	all map[net.Conn]bool
}

func (c *conns) add(conn net.Conn) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.all == nil {
		c.all = map[net.Conn]bool{}
	}
	c.all[conn] = true
}

func (c *conns) remove(conn net.Conn) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.all, conn)
}

func (c *conns) close() {
	c.mu.Lock()
	all := slices.Collect(maps.Keys(c.all))
	c.mu.Unlock()
	for _, conn := range all {
		conn.Close()
	}
}
