// Command remotetest is the host's side of remote connections for the app's own tests of it, which
// hold the other end of every connection and port: `pnpm test:core` puts it in place of the server
// they were written for. It is not part of the app.
package main

import (
	"context"
	"crypto/ecdh"
	"encoding/json/v2"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/pipe"
	"github.com/kettuai/kettu/native/core/internal/remote/devices"
	"github.com/kettuai/kettu/native/core/internal/remote/forward"
	"github.com/kettuai/kettu/native/core/internal/remote/pairing"
	"github.com/kettuai/kettu/native/core/internal/remote/port"
	"github.com/kettuai/kettu/native/core/internal/remote/protocol"
	"github.com/kettuai/kettu/native/core/internal/remote/relay"
	"github.com/kettuai/kettu/native/core/internal/remote/rpc"
	"github.com/kettuai/kettu/native/core/internal/remote/server"
	"github.com/kettuai/kettu/native/core/internal/remote/texts"
	"github.com/kettuai/kettu/native/core/internal/remote/transfer"
	"github.com/kettuai/kettu/native/core/internal/remote/uploads"
)

func main() {
	out := pipe.NewWriter(pipe.Stdout)
	hosts := map[string]*host{}
	out.Send(map[string]any{"type": "ready"})
	err := pipe.Serve(os.Stdin, func(request *pipe.Request) {
		h := hosts[request.Service]
		if request.Op == "open" {
			h = open(out, request)
			hosts[request.Service] = h
			h.reply(request.ID, nil)
			return
		}
		if !h.data(request) {
			go func() { h.reply(request.ID, h.call(request)) }()
		}
	})
	if err != nil {
		panic(err)
	}
}

// host is one server of a test.
type host struct {
	name    string
	out     *pipe.Writer
	server  *server.Server
	devices *devices.Store
	log     *devices.Activity
	codes   *pairing.Codes
	asks    *pairing.Requests
	inbox   *transfer.Service
	tunnels *forward.Tunnels

	mu    sync.Mutex
	last  int64
	ends  map[int64]*queue
	asked map[int64]chan js.Value
}

type opening struct {
	Folder  string            `json:"folder"`
	Key     []byte            `json:"key"`
	Stored  js.Value          `json:"stored"`
	Said    map[string]string `json:"said"`
	English map[string]string `json:"english"`
	Methods server.Methods    `json:"methods"`
	Times   map[string]int64  `json:"times"`
	Has     map[string]bool   `json:"has"`
	Asks    bool              `json:"asks"`
	// Services are those a data lane has streams for.
	Services map[string]js.Value `json:"services"`
	facts
}

type facts struct {
	Host         protocol.Host      `json:"host"`
	Addresses    []protocol.Address `json:"addresses"`
	Terminal     bool               `json:"terminal"`
	Relay        *relay.Place       `json:"relay"`
	RelayID      string             `json:"relayId"`
	Account      string             `json:"account"`
	Client       string             `json:"clientId"`
	ReverseHosts bool               `json:"reverseHosts"`
	Daemon       js.Value           `json:"daemon"`
}

func check(err error) {
	if err != nil {
		panic(err)
	}
}

func open(out *pipe.Writer, request *pipe.Request) *host {
	var o opening
	check(json.Unmarshal(request.Body, &o, js.Lenient))
	h := &host{name: request.Service, out: out, ends: map[int64]*queue{}, asked: map[int64]chan js.Value{}}
	log := func(level, text string) { h.send("log", "level", level, "text", text) }
	check(os.MkdirAll(o.Folder, 0o700))
	check(os.WriteFile(filepath.Join(o.Folder, "devices.json"), o.Stored, 0o600))
	key, err := ecdh.X25519().NewPrivateKey(o.Key)
	check(err)
	h.devices, err = devices.Open(o.Folder, log)
	check(err)
	h.log, err = devices.OpenActivity(o.Folder, log)
	check(err)
	words := &texts.Texts{}
	words.Set(o.Said, o.English)
	folder, err := uploads.Open(filepath.Join(o.Folder, "uploads"), words)
	check(err)
	h.codes = &pairing.Codes{
		Payload: func() pairing.Payload {
			var said struct {
				Addresses []protocol.Address `json:"addresses"`
				Relay     *relay.Place       `json:"relay"`
			}
			check(json.Unmarshal(h.ask("payload"), &said, js.Lenient))
			return pairing.Payload{HostKey: [32]byte(key.PublicKey().Bytes()), Addresses: said.Addresses, Relay: said.Relay}
		},
		Send: func(opener int64, state pairing.State) { h.send("pairing", "opener", opener, "state", state) },
	}
	h.asks = &pairing.Requests{Send: func(p pairing.Progress) { h.send("progress", "event", p) }}
	h.asks.SetOn(o.Asks)
	options := server.Options{
		Key: key, Devices: h.devices, Activity: h.log, Codes: h.codes, Requests: h.asks, Uploads: folder,
		Texts: words, Ports: ports{h}, Methods: o.Methods,
		Joined:  func(device devices.Device, via string) { h.send("joined", "device", device, "via", via) },
		Changed: func() { h.send("changed") },
		Log:     log,
		Delivered: func(level, text string, fields any) {
			h.send("delivered", "level", level, "text", text, "fields", fields)
		},
	}
	for name, time := range map[string]*time.Duration{
		"hello": &options.Times.Hello, "hold": &options.Times.Hold, "away": &options.Times.Away,
		"awayBehind": &options.Times.AwayBehind, "quiet": &options.Times.Quiet, "silent": &options.Times.Silent,
		"laneIdle": &options.Times.LaneIdle,
	} {
		*time = milliseconds(o.Times[name])
	}
	if o.Has["admin"] {
		options.Admin = func(device, method string, params js.Value, answer func(js.Value, *rpc.Error)) {
			asked := []any{"device", device, "method", method}
			if params != nil {
				asked = append(asked, "params", append(js.Value(nil), params...))
			}
			go func() { answer(outcome(h.ask("admin", asked...))) }()
		}
	}
	if o.Has["notifications"] {
		options.Notifications = notifications{h}
	}
	if o.Has["regions"] {
		options.Regions = regions{h}
	}
	options.Services = map[string]func(*server.LaneRequest){}
	for name, has := range o.Services {
		if name == "forward" {
			tunnels := h.forwards(has)
			h.tunnels = tunnels
			options.Services["core:forward"] = func(asked *server.LaneRequest) {
				tunnels.Serve(asked.Incoming, asked.Device, string(asked.Via))
			}
			options.Services["core:ports"] = func(asked *server.LaneRequest) { tunnels.List(asked.Incoming) }
			continue
		}
		files := h.files(name, has, words)
		answer := files.Files
		if name == "inbox" {
			h.inbox, answer = files, files.Drop
		}
		options.Services["core:"+name] = func(asked *server.LaneRequest) { answer(asked.Incoming, asked.Device) }
	}
	h.server = server.New(options, server.Facts(o.facts))
	return h
}

func milliseconds(n int64) time.Duration { return time.Duration(n) * time.Millisecond }

// send tells the test something: a type, and then names with their values.
func (h *host) send(kind string, fields ...any) {
	message := map[string]any{"service": h.name, "type": kind}
	for i := 0; i < len(fields); i += 2 {
		message[fields[i].(string)] = fields[i+1]
	}
	h.out.Send(message)
}

func (h *host) reply(id int64, value any) { h.send("reply", "id", id, "value", value) }

// next is a number that nothing else has.
func (h *host) next() int64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.last++
	return h.last
}

// ask asks the test something and waits for what it says.
func (h *host) ask(what string, fields ...any) js.Value {
	answer := make(chan js.Value, 1)
	id := h.next()
	h.mu.Lock()
	h.asked[id] = answer
	h.mu.Unlock()
	h.send("ask", append(fields, "ask", id, "what", what)...)
	return <-answer
}

// outcome reads what a request gave.
func outcome(said js.Value) (js.Value, *rpc.Error) {
	fields := said.Object()
	if failed := rpc.ErrorOf(fields["error"]); failed != nil {
		return nil, failed
	}
	return fields["result"], nil
}

// queue is what came for one end of a connection or a port and was not read yet.
type queue struct {
	mu     sync.Mutex
	ready  sync.Cond
	items  [][]byte
	closed bool
	// taken is told that the test took what was written last.
	taken chan struct{}
	done  chan struct{}
}

// end keeps an end under the id the test gave it, or a new one.
func (h *host) end(id int64) (int64, *queue) {
	q := &queue{taken: make(chan struct{}, 1), done: make(chan struct{})}
	q.ready.L = &q.mu
	if id == 0 {
		id = h.next()
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ends[id] = q
	return id, q
}

func (q *queue) put(item []byte) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.items = append(q.items, item)
	q.ready.Signal()
}

func (q *queue) close() {
	q.mu.Lock()
	defer q.mu.Unlock()
	if !q.closed {
		q.closed = true
		close(q.done)
		q.ready.Broadcast()
	}
}

func (q *queue) take() ([]byte, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for len(q.items) == 0 {
		if q.closed {
			return nil, io.EOF
		}
		q.ready.Wait()
	}
	item := q.items[0]
	q.items = q.items[1:]
	return item, nil
}

// transport is a device's connection, whose other end the test has.
type transport struct {
	*queue
	host *host
	id   int64
}

func (t transport) Read() ([]byte, error) { return t.take() }

func (t transport) Write(message []byte) error {
	t.host.send("data", "end", t.id, "data", message)
	select {
	case <-t.taken:
		return nil
	case <-t.done:
		return errors.New("the connection is closed")
	}
}

func (t transport) Close() error {
	t.close()
	t.host.send("closed", "end", t.id)
	return nil
}

type ports struct{ *host }

func (p ports) open(kind string, device server.PortDevice, via string) (*port.Port, error) {
	id, q := p.end(0)
	if !p.ask("port", "end", id, "host", kind, "device", device, "via", via).IsTrue() {
		return nil, errors.New("the host does not run")
	}
	ours, theirs := net.Pipe()
	go func() {
		for {
			data, err := q.take()
			if err != nil {
				theirs.Close()
				return
			}
			theirs.Write(data)
		}
	}()
	go func() {
		buffer := make([]byte, 64<<10)
		for {
			n, err := theirs.Read(buffer)
			if n > 0 {
				p.send("data", "end", id, "data", buffer[:n])
			}
			if err != nil {
				q.close()
				p.send("closed", "end", id)
				return
			}
		}
	}()
	return port.New(ours), nil
}

func (p ports) Agent(_ context.Context, device server.PortDevice) (*port.Port, error) {
	return p.open("agent", device, "")
}

func (p ports) Terminals(_ context.Context, device server.PortDevice) (*port.Port, error) {
	return p.open("terminals", device, "")
}

func (p ports) Phones(_ context.Context, device server.PortDevice) (*port.Port, error) {
	return p.open("phones", device, "")
}

func (p ports) Desktop(_ context.Context, device server.PortDevice, via string) (*port.Port, error) {
	return p.open("desktop", device, via)
}

type notifications struct{ *host }

func (n notifications) Get(device string) js.Value {
	return n.ask("notifications.get", "device", device)
}

func (n notifications) Set(device string, params js.Value) (js.Value, *rpc.Error) {
	return outcome(n.ask("notifications.set", "device", device, "params", params))
}

func (n notifications) Forget(device string) { n.ask("notifications.forget", "device", device) }
func (n notifications) Changed()             { n.send("notifications.changed") }

type regions struct{ *host }

func (r regions) Offered() bool     { return r.ask("regions.offered").IsTrue() }
func (r regions) List() server.Told { return r.told("regions.list") }
func (r regions) Own() server.Told  { return r.told("regions.own") }

func (r regions) told(what string) server.Told {
	fields := r.ask(what).Object()
	told := server.Told{Message: fields["message"]}
	told.What, _ = fields["what"].String()
	told.Times, _ = fields["times"].String()
	return told
}

func (r regions) Prefers(device string, message js.Value) {
	r.ask("regions.prefers", "device", device, "message", message)
}

func (r regions) Seen(device string) { r.ask("regions.seen", "device", device) }

// data takes what belongs to an end or answers a question, each in its order; false for a call.
func (h *host) data(request *pipe.Request) bool {
	var m struct {
		End   int64    `json:"end"`
		Data  []byte   `json:"data"`
		Ask   int64    `json:"ask"`
		Value js.Value `json:"value"`
	}
	switch request.Op {
	case "data", "taken", "closed", "told":
		check(request.Read(&m))
	default:
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	switch q := h.ends[m.End]; request.Op {
	case "data":
		q.put(m.Data)
	case "taken":
		select {
		case q.taken <- struct{}{}:
		default:
		}
	case "closed":
		q.close()
	case "told":
		h.asked[m.Ask] <- m.Value
		delete(h.asked, m.Ask)
	}
	return true
}
