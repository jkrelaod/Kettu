// Package forward leads devices to servers on this computer: to those whose pages an agent opened for
// them, and to those they ask for by themselves. A connection of a device is a stream, and one to the
// server here.
package forward

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"net"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/channel"
	"github.com/kettuai/kettu/native/core/internal/remote/rpc"
	"github.com/kettuai/kettu/native/core/internal/remote/texts"
)

const (
	// mostPages is how many connections a device may have to pages, and mostGranted how many ports an
	// agent can open for it.
	mostPages   = 32
	mostGranted = 256
	// mostBeside is how many more ports one call can open.
	mostBeside = 8
	// mostUnwritten is how many bytes wait for a server that reads nothing.
	mostUnwritten = 8 << 20
	// silence is how long nothing may come from one side once the other has ended.
	silence = time.Minute
	// keep is the longest buffer that stays while nothing waits in it.
	keep = 256 << 10
)

// Pages are the connections of one session to pages that an agent opened in it. The device sends and
// gets their bytes on the connection of the session, where it cannot be asked to wait.
type Pages struct {
	Texts *texts.Texts
	// Send sends bytes, which it keeps, once the device took most of those before.
	Send func(ctx context.Context, stream uint32, data []byte) error
	// End tells the device that no more comes, or why the connection is over.
	End func(stream uint32, why *rpc.Error)
	Log func(level, text string)
	// Silence is a minute unless a test sets it.
	Silence time.Duration

	mu      sync.Mutex
	closed  bool
	granted map[page]bool
	open    map[uint32]*visit
}

// page is a port of this computer in a session of an agent.
type page struct {
	session, host string
	port          int
}

// loopback has the addresses of each host that a page can have.
var loopback = map[string][]netip.Addr{
	"localhost": {netip.IPv6Loopback(), netip.AddrFrom4([4]byte{127, 0, 0, 1})},
	"127.0.0.1": {netip.AddrFrom4([4]byte{127, 0, 0, 1})},
	"::1":       {netip.IPv6Loopback()},
}

// pageOf reads a page, whose host is empty when it is none.
func pageOf(session string, value js.Value) page {
	fields := value.Fields("host", "port")
	host, _ := fields[0].String()
	port := portOf(fields[1])
	if loopback[host] == nil || port == 0 {
		return page{}
	}
	return page{session, host, port}
}

// portOf reads a port, or gives 0.
func portOf(value js.Value) int {
	if port, ok := value.SafeInteger(); ok && 0 < port && port < 1<<16 {
		return int(port)
	}
	return 0
}

// Observe reads an event on its way to the device. One that has the device open a page of this computer
// grants it the page's port, and those the call names beside it.
func (p *Pages) Observe(event js.Value) {
	fields := event.Fields("type", "call")
	if kind, _ := fields[0].String(); kind != "browser.call" {
		return
	}
	call := fields[1].Fields("sessionId", "forward", "forwards")
	session, ok := call[0].String()
	first := pageOf(session, call[1])
	if !ok || first.host == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.granted == nil {
		p.granted = map[page]bool{}
	}
	beside := call[2].Array()
	for _, value := range append([]js.Value{call[1]}, beside[:min(len(beside), mostBeside)]...) {
		if page := pageOf(session, value); page.host != "" && len(p.granted) < mostGranted {
			p.granted[page] = true
		}
	}
}

// Open connects a stream of the device with the page it names.
func (p *Pages) Open(stream uint32, asked js.Value) {
	session, ok := asked.Fields("sessionId")[0].String()
	page := pageOf(session, asked)
	p.mu.Lock()
	var refused *rpc.Error
	switch {
	case p.closed:
		p.mu.Unlock()
		return
	case !ok || page.host == "" || !p.granted[page]:
		refused = p.Texts.Error("forbidden", "remote.portNotOpened")
	case len(p.open) >= mostPages:
		refused = p.Texts.Error("busy", "remote.forwardsBusy", "max", mostPages)
	}
	if refused != nil {
		p.mu.Unlock()
		p.End(stream, refused)
		return
	}
	v := &visit{of: p, stream: stream, page: page, came: make(chan struct{}, 1)}
	v.ctx, v.cancel = context.WithCancel(context.Background())
	if p.open == nil {
		p.open = map[uint32]*visit{}
	}
	p.open[stream] = v
	p.mu.Unlock()
	go v.run()
}

// late is when a side that says nothing is given up.
func (p *Pages) late() time.Time { return time.Now().Add(cmp.Or(p.Silence, silence)) }

func (p *Pages) at(stream uint32) *visit {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.open[stream]
}

// Bytes takes what the device sends to a server. It tells false when the stream is none of these.
func (p *Pages) Bytes(stream uint32, data []byte) bool {
	v := p.at(stream)
	if v == nil {
		return false
	}
	if !v.take(data) {
		v.over(p.Texts.Error("busy", "remote.devServerSlow"))
	}
	return true
}

// CloseWrite is the device's word that it sends no more.
func (p *Pages) CloseWrite(stream uint32) bool {
	v := p.at(stream)
	if v != nil {
		v.endOfDevice()
	}
	return v != nil
}

// Cancel is the device giving a connection up.
func (p *Pages) Cancel(stream uint32) bool {
	v := p.at(stream)
	if v != nil {
		v.leave()
	}
	return v != nil
}

// Drop ends all connections without a word, when that of the device is gone with what was on its way.
func (p *Pages) Drop() {
	p.mu.Lock()
	open := p.open
	p.open = nil
	p.mu.Unlock()
	for _, v := range open {
		v.cancel()
	}
}

// Close ends them with their session, and takes back what was granted.
func (p *Pages) Close() {
	p.mu.Lock()
	p.closed, p.granted = true, nil
	p.mu.Unlock()
	p.Drop()
}

// visit is one connection to a page.
type visit struct {
	of     *Pages
	stream uint32
	page   page
	// ctx ends with the visit.
	ctx    context.Context
	cancel context.CancelFunc

	mu   sync.Mutex
	conn *net.TCPConn
	// waiting is what the device sent that the server has not taken, and unwritten how much that is with
	// what is being written.
	waiting   []byte
	unwritten int
	// deviceEnded and serverEnded tell which side sends no more.
	deviceEnded, serverEnded bool
	// came has a mark when there is something new to write.
	came chan struct{}
}

// leave takes the visit away, and tells whether it was still there. Only who ends it tells the device.
func (v *visit) leave() bool {
	v.of.mu.Lock()
	there := v.of.open[v.stream] == v
	if there {
		delete(v.of.open, v.stream)
	}
	v.of.mu.Unlock()
	v.cancel()
	return there
}

func (v *visit) over(why *rpc.Error) {
	if v.leave() {
		v.of.End(v.stream, why)
	}
}

// failed ends the visit for an error of the connection to the server.
func (v *visit) failed(err error) {
	if !v.leave() {
		return
	}
	why := &rpc.Error{Code: "unavailable", Message: v.of.Texts.Say("remote.forwardEnded")}
	if isRefused(err) {
		why.Message = v.of.Texts.Say("remote.nothingListens", "port", v.page.port)
	}
	v.of.Log("info", fmt.Sprintf("A forward to port %d failed: %s", v.page.port, codeOf(err)))
	v.of.End(v.stream, why)
}

func (v *visit) silent() { v.over(v.of.Texts.Error("timeout", "remote.forwardEnded")) }

func (v *visit) run() {
	conn, err := dial(v.ctx, loopback[v.page.host], v.page.port)
	if err != nil {
		v.failed(err)
		return
	}
	defer conn.Close()
	defer context.AfterFunc(v.ctx, func() { conn.Close() })()
	v.mu.Lock()
	v.conn = conn
	v.mu.Unlock()
	written := make(chan struct{})
	go func() {
		defer close(written)
		v.write()
	}()
	v.read()
	<-written
	v.leave() // Both sides ended as they should, unless it is gone already.
}

// read passes on what the server sends.
func (v *visit) read() {
	buffer := make([]byte, channel.BytesPerFrame)
	for {
		v.mu.Lock()
		if v.deviceEnded {
			// Only the wait for the server counts, and not that for the device.
			v.conn.SetReadDeadline(v.of.late())
		}
		v.mu.Unlock()
		n, err := v.conn.Read(buffer)
		if n > 0 && v.of.Send(v.ctx, v.stream, slices.Clone(buffer[:n])) != nil {
			v.leave()
			return
		}
		switch {
		case err == nil:
		case err == io.EOF:
			v.mu.Lock()
			v.serverEnded = true
			v.mu.Unlock()
			if v.of.at(v.stream) == v {
				v.of.End(v.stream, nil)
			}
			v.wake()
			return
		case isLate(err):
			v.silent()
			return
		default:
			v.failed(err)
			return
		}
	}
}

// write passes on what the device sends.
func (v *visit) write() {
	var data []byte
	for {
		v.mu.Lock()
		data, v.waiting = v.waiting, data[:0]
		v.unwritten = len(data)
		if len(data) == 0 {
			data, v.waiting = small(data), small(v.waiting)
		}
		deviceEnded, serverEnded := v.deviceEnded, v.serverEnded
		v.mu.Unlock()
		if len(data) > 0 {
			if _, err := v.conn.Write(data); err != nil {
				v.failed(err)
				return
			}
			continue
		}
		if deviceEnded {
			v.conn.CloseWrite()
			return
		}
		var late <-chan time.Time
		if serverEnded {
			late = time.After(time.Until(v.of.late()))
		}
		select {
		case <-v.came:
		case <-late:
			v.silent()
			return
		case <-v.ctx.Done():
			return
		}
	}
}

// small is a buffer that waits for its next use, or none for one that holds much.
func small(buffer []byte) []byte {
	if cap(buffer) > keep {
		return nil
	}
	return buffer
}

func (v *visit) wake() {
	select {
	case v.came <- struct{}{}:
	default:
	}
}

// take keeps bytes until the server takes them, or tells that there are too many.
func (v *visit) take(data []byte) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.deviceEnded {
		return true
	}
	if v.unwritten+len(v.waiting)+len(data) > mostUnwritten {
		return false
	}
	v.waiting = append(v.waiting, data...)
	v.wake()
	return true
}

func (v *visit) endOfDevice() {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.deviceEnded {
		return
	}
	v.deviceEnded = true
	if v.conn != nil {
		v.conn.SetReadDeadline(v.of.late())
	}
	v.wake()
}
