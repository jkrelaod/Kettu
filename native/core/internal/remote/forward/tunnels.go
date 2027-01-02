package forward

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/channel"
	"github.com/kettuai/kettu/native/core/internal/remote/devices"
	"github.com/kettuai/kettu/native/core/internal/remote/lane"
	"github.com/kettuai/kettu/native/core/internal/remote/rpc"
)

const (
	// mostTunnels is how many connections a device may have.
	mostTunnels = 64
	// patience is how long a server may take to answer, and idle how long a connection may say nothing.
	patience = 10 * time.Second
	idle     = 10 * time.Minute
)

// Tunnels are the connections that devices ask for by themselves, each a stream of a data lane, and the
// list of what there is to connect to.
type Tunnels struct {
	// Rules are what the owner allows now.
	Rules func() Rules
	// Changed hears of all connections whenever one comes or goes.
	Changed func([]Tunnel)
	Log     func(level, text string)

	// Listening finds the servers of this computer and LookUp the addresses of a name, for the tests.
	// Most, Idle and Patience are those of this package unless one sets them.
	Listening      func(context.Context) ([]Port, error)
	LookUp         func(ctx context.Context, name string) ([]netip.Addr, error)
	Most           int
	Idle, Patience time.Duration
	dial           func(ctx context.Context, addresses []netip.Addr, port int) (socket, error)

	mu     sync.Mutex
	closed bool
	last   int
	open   []*tunnel
}

// Rules are what the owner of this computer lets devices connect to.
type Rules struct {
	// On is set when devices may connect to this computer at all, and Nearby when also to others in its
	// network.
	On, Nearby bool
	// Blocked tells the ports that are Kettu's own.
	Blocked func(port int) bool
}

// Tunnel is a connection as the owner sees it.
type Tunnel struct {
	ID     string `json:"id"`
	Device string `json:"deviceId"`
	Name   string `json:"deviceName"`
	Host   string `json:"host"`
	Port   int    `json:"port"`
	Via    string `json:"via"`
	Opened int64  `json:"openedAt"`
}

// socket is a connection with a server.
type socket interface {
	net.Conn
	CloseWrite() error
}

type tunnel struct {
	Tunnel
	// ctx ends when the owner closes the connection, or nothing came for long. Its cause is an
	// *rpc.Error for the device.
	ctx    context.Context
	cancel context.CancelCauseFunc
	// nearby tells that the server is on another computer.
	nearby bool
}

const (
	off        = "Loopback port forwarding is disabled on this host"
	offNearby  = "LAN port forwarding is disabled on this host"
	notAllowed = "Target address is outside allowed loopback and private LAN (RFC1918/ULA) ranges"
)

func forbidden(text string) *rpc.Error { return &rpc.Error{Code: "forbidden", Message: text} }

// target is where a device wants to connect to.
type target struct {
	host    string
	port    int
	site    site
	address netip.Addr
}

// targetOf reads it, unless the owner does not allow it or there is no such thing.
func targetOf(asked js.Object, rules Rules) (target, *rpc.Error) {
	invalid := func(text string) (target, *rpc.Error) {
		return target{}, &rpc.Error{Code: "invalid_params", Message: text}
	}
	if asked == nil {
		return invalid("Forward target metadata must be an object with host and port")
	}
	host, _ := asked["host"].String()
	t := target{host: host, port: portOf(asked["port"])}
	if host == "" {
		return invalid("Forward target host must be a non-empty loopback address")
	}
	t.site, t.address = siteOf(host)
	if host != "127.0.0.1" && host != "::1" {
		switch {
		case !rules.Nearby:
			return target{}, forbidden("Only loopback hosts 127.0.0.1 and ::1 are allowed")
		case t.site == broken:
			return invalid("Forward target host is not a valid IP address or hostname")
		case t.site == outside:
			return target{}, forbidden("Only loopback and private LAN (RFC1918/ULA) addresses are allowed")
		}
	}
	if t.port == 0 {
		return invalid("Forward target port must be an integer between 1 and 65535")
	}
	if t.address.IsValid() {
		t.host = t.address.String()
	}
	return t, nil
}

// permit tells why a device may not connect to an address, or nil.
func (r Rules) permit(address netip.Addr, port int) *rpc.Error {
	switch at, _ := siteAt(address); {
	case !r.On:
		return forbidden(off)
	case at == here && r.Blocked(port):
		return forbidden(fmt.Sprintf("Target loopback port %d is blocked on this host", port))
	case at == nearby && !r.Nearby:
		return forbidden(offNearby)
	case at != here && at != nearby:
		return forbidden(notAllowed)
	}
	return nil
}

// rules are what the owner allows now, which is nothing once this is closed.
func (s *Tunnels) rules() Rules {
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	rules := s.Rules()
	rules.On = rules.On && !closed
	return rules
}

// Serve connects a stream of a device with the server it asks for.
func (s *Tunnels) Serve(asked *lane.Incoming, device devices.Device, via string) {
	rules := s.rules()
	if !rules.On {
		asked.Reject(forbidden(off))
		return
	}
	to, failed := targetOf(asked.Meta, rules)
	if failed == nil && to.site == here && rules.Blocked(to.port) {
		failed = forbidden(fmt.Sprintf("Target loopback port %d is blocked on this host", to.port))
	}
	var t *tunnel
	if failed == nil {
		t, failed = s.begin(to, device, via)
	}
	if failed != nil {
		asked.Reject(failed)
		return
	}
	// The place is free before the device hears that the connection is over, for one that tries again.
	conn, failed := s.connect(t, to)
	if failed != nil {
		s.end(t)
		asked.Reject(failed)
		return
	}
	stream := asked.Accept()
	why := s.carry(t, stream, conn)
	conn.Close()
	s.end(t)
	if why != nil {
		stream.Cancel(why)
	}
}

// begin takes one of the device's places, before anything that takes time.
func (s *Tunnels) begin(to target, device devices.Device, via string) (*tunnel, *rpc.Error) {
	most := cmp.Or(s.Most, mostTunnels)
	s.mu.Lock()
	count := 0
	for _, t := range s.open {
		if t.Device == device.ID {
			count++
		}
	}
	switch {
	case s.closed:
		s.mu.Unlock()
		return nil, forbidden(off)
	case count >= most:
		s.mu.Unlock()
		return nil, &rpc.Error{Code: "busy", Message: fmt.Sprintf("Device exceeded maximum concurrent forwards (%d)", most)}
	}
	s.last++
	t := &tunnel{nearby: to.site == nearby, Tunnel: Tunnel{ID: fmt.Sprintf("fwd-%d", s.last), Device: device.ID,
		Name: cmp.Or(device.Name, device.ID), Host: to.host, Port: to.port, Via: via, Opened: time.Now().UnixMilli()}}
	t.ctx, t.cancel = context.WithCancelCause(context.Background())
	s.open = append(s.open, t)
	s.mu.Unlock()
	s.changed()
	return t, nil
}

func (s *Tunnels) end(t *tunnel) {
	t.cancel(nil)
	s.mu.Lock()
	s.open = slices.DeleteFunc(s.open, func(other *tunnel) bool { return other == t })
	s.mu.Unlock()
	s.changed()
}

func (s *Tunnels) changed() {
	if s.Changed != nil {
		s.Changed(s.Open())
	}
}

// Open are all connections, the oldest first.
func (s *Tunnels) Open() []Tunnel {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := make([]Tunnel, len(s.open))
	for i, t := range s.open {
		list[i] = t.Tunnel
	}
	return list
}

// connect connects with a server, whose address is checked again once it is known.
func (s *Tunnels) connect(t *tunnel, to target) (socket, *rpc.Error) {
	ctx, cancel := context.WithTimeout(t.ctx, cmp.Or(s.Patience, patience))
	defer cancel()
	addresses := []netip.Addr{to.address}
	if to.site == here && !to.address.IsValid() {
		addresses = loopback["localhost"] // Whatever the system says of such a name.
	} else if to.site == named {
		found, failed := s.addressesOf(ctx, to)
		if failed != nil {
			return nil, failed
		}
		addresses = found
	}
	connect := s.dial
	if connect == nil {
		connect = func(ctx context.Context, addresses []netip.Addr, port int) (socket, error) {
			return dial(ctx, addresses, port)
		}
	}
	conn, err := connect(ctx, addresses, to.port)
	if why, ok := errors.AsType[*rpc.Error](context.Cause(t.ctx)); ok {
		if err == nil {
			conn.Close()
		}
		return nil, forbidden(why.Message)
	}
	if err != nil {
		text := "Could not connect to %s:%d"
		if isRefused(err) {
			text = "Nothing is listening on %s:%d"
		} else if isLate(err) {
			text = "Timed out connecting to %s:%d"
		}
		return nil, &rpc.Error{Code: "unavailable", Message: fmt.Sprintf(text, to.host, to.port)}
	}
	// The owner may have changed the rules meanwhile.
	address := conn.RemoteAddr().(*net.TCPAddr).AddrPort().Addr()
	if failed := s.rules().permit(address, to.port); failed != nil {
		conn.Close()
		return nil, failed
	}
	at, _ := siteAt(address)
	s.mu.Lock()
	defer s.mu.Unlock()
	t.nearby = at == nearby
	return conn, nil
}

// addressesOf looks a name up, and leaves out the addresses that the device may not connect to. When
// one of them is a port of Kettu's own, somebody tries to get there by another name.
func (s *Tunnels) addressesOf(ctx context.Context, to target) ([]netip.Addr, *rpc.Error) {
	find := s.LookUp
	if find == nil {
		find = lookUp
	}
	found, _ := find(ctx, to.host)
	var addresses []netip.Addr
	var refused *rpc.Error
	rules := s.rules()
	for _, address := range found {
		at, short := siteAt(address)
		why := rules.permit(address, to.port)
		switch {
		case why == nil:
			addresses = append(addresses, short)
		case at == here:
			return nil, why
		default:
			refused = cmp.Or(refused, why)
		}
	}
	if len(addresses) == 0 {
		return nil, cmp.Or(refused, &rpc.Error{Code: "unavailable", Message: fmt.Sprintf("Could not connect to %s:%d", to.host, to.port)})
	}
	return addresses, nil
}

// carry passes on what both sides say until both have ended, and gives the reason for the device when
// it is over before.
func (s *Tunnels) carry(t *tunnel, stream *lane.Stream, conn socket) *rpc.Error {
	wait := cmp.Or(s.Idle, idle)
	quiet := time.AfterFunc(wait, func() {
		if t.ctx.Err() == nil {
			s.Log("info", fmt.Sprintf("Closing idle forward tunnel %s:%d for device %s", t.Host, t.Port, t.Device))
			t.cancel(&rpc.Error{Code: "timeout", Message: "Forward tunnel closed due to inactivity"})
		}
	})
	defer quiet.Stop()
	heard := func() { quiet.Reset(wait) }
	ends := make(chan error, 2)
	go func() {
		err := pass(conn, stream, heard)
		if err == nil {
			err = conn.CloseWrite()
		}
		ends <- err
	}()
	go func() {
		err := pass(stream, conn, heard)
		if err == nil {
			err = stream.CloseWrite()
		}
		ends <- err
	}()
	over := stream.Done()
	for left := 2; left > 0; {
		select {
		case err := <-ends:
			if left--; err != nil && stream.Err() == nil {
				return &rpc.Error{Code: "unavailable", Message: fmt.Sprintf("Loopback connection error (%s)", codeOf(err))}
			} else if err != nil {
				return nil
			}
		case <-over:
			if stream.Err() != nil {
				return nil
			}
			over = nil // It ended as it should, and the server gets the last of it now.
		case <-t.ctx.Done():
			why, _ := errors.AsType[*rpc.Error](context.Cause(t.ctx))
			return why
		}
	}
	return nil
}

// pass copies until the end, and tells of all that comes.
func pass(to io.Writer, from io.Reader, heard func()) error {
	buffer := make([]byte, channel.BytesPerFrame)
	for {
		n, err := from.Read(buffer)
		if n > 0 {
			heard()
			if _, err := to.Write(buffer[:n]); err != nil {
				return err
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// drop closes the connections that the owner does not want any more.
func (s *Tunnels) drop(why string, isOne func(*tunnel) bool) {
	s.mu.Lock()
	var gone []*tunnel
	for _, t := range s.open {
		if isOne(t) {
			gone = append(gone, t)
		}
	}
	s.mu.Unlock()
	for _, t := range gone {
		t.cancel(&rpc.Error{Code: "unavailable", Message: why})
	}
}

// Drop closes all connections.
func (s *Tunnels) Drop(why string) { s.drop(why, func(*tunnel) bool { return true }) }

// DropDevice closes those of a device.
func (s *Tunnels) DropDevice(id, why string) {
	s.drop(why, func(t *tunnel) bool { return t.Device == id })
}

// DropNearby closes those to other computers.
func (s *Tunnels) DropNearby(why string) { s.drop(why, func(t *tunnel) bool { return t.nearby }) }

// Close closes all of them and takes no more.
func (s *Tunnels) Close(why string) {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.Drop(why)
}

// Port is a server that listens on the loopback of this computer.
type Port struct {
	Host string `json:"host"`
	Port int    `json:"port"`
	// Process is the name of its program, without anything that it was started with.
	Process string `json:"process,omitzero"`
}

// mostPorts is how many of them are told.
const mostPorts = 512

// Ports are the servers that devices may connect to, by their ports.
func (s *Tunnels) Ports(ctx context.Context) ([]Port, error) {
	rules := s.rules()
	if !rules.On {
		return nil, nil
	}
	find := s.Listening
	if find == nil {
		find = listening
	}
	found, err := find(ctx)
	if err != nil {
		return nil, err
	}
	at := map[Port]int{}
	list := []Port{}
	for _, port := range found {
		port.Process = programOf(port.Process)
		where := Port{Host: port.Host, Port: port.Port}
		if port.Host != "127.0.0.1" && port.Host != "::1" || port.Port < 1 || port.Port >= 1<<16 || rules.Blocked(port.Port) {
			continue
		}
		if i, known := at[where]; known {
			list[i].Process = cmp.Or(list[i].Process, port.Process)
			continue
		}
		at[where] = len(list)
		list = append(list, port)
	}
	slices.SortFunc(list, func(a, b Port) int { return cmp.Or(a.Port-b.Port, strings.Compare(b.Host, a.Host)) })
	return list[:min(len(list), mostPorts)], nil
}

// List tells a device of them, on a stream with the JSON of the list.
func (s *Tunnels) List(asked *lane.Incoming) {
	disabled := forbidden("Loopback port discovery is disabled on this host")
	if !s.rules().On {
		asked.Reject(disabled)
		return
	}
	list, err := s.Ports(context.Background())
	switch {
	case err != nil:
		asked.Reject(&rpc.Error{Code: "internal", Message: err.Error()})
	case !s.rules().On:
		asked.Reject(disabled)
	default:
		stream := asked.Accept()
		if _, err := io.WriteString(stream, js.Stringify(list)); err == nil {
			stream.CloseWrite()
		}
	}
}
