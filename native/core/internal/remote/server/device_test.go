package server

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"io"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/channel"
	"github.com/kettuai/kettu/native/core/internal/remote/devices"
	"github.com/kettuai/kettu/native/core/internal/remote/noise"
	"github.com/kettuai/kettu/native/core/internal/remote/pairing"
	"github.com/kettuai/kettu/native/core/internal/remote/port"
	"github.com/kettuai/kettu/native/core/internal/remote/protocol"
	"github.com/kettuai/kettu/native/core/internal/remote/texts"
	"github.com/kettuai/kettu/native/core/internal/remote/uploads"
)

// host is a server with a paired device, whose other hosts are the test's.
type host struct {
	*Server
	t      *testing.T
	folder string
	key    *ecdh.PrivateKey
	id     string

	mu sync.Mutex
	// asked is what reached the agent host, whose open ports these are.
	asked []string
	ports map[*port.Port]bool
	logs  []string
	// answer is what the agent host says to a request.
	answer func(p *port.Port, m message)
}

func newKey(t testing.TB) *ecdh.PrivateKey {
	t.Helper()
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func start(t *testing.T) *host {
	t.Helper()
	h := &host{t: t, folder: t.TempDir(), key: newKey(t), ports: map[*port.Port]bool{}}
	h.answer = func(p *port.Port, m message) {
		p.Send(js.Value(js.Stringify(map[string]any{"type": "response", "id": m.id, "result": m.params})))
	}
	log := func(level, text string) {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.logs = append(h.logs, level+": "+text)
	}
	store, err := devices.Open(h.folder, log)
	if err != nil {
		t.Fatal(err)
	}
	activity, err := devices.OpenActivity(h.folder, log)
	if err != nil {
		t.Fatal(err)
	}
	words := &texts.Texts{}
	folder, err := uploads.Open(filepath.Join(h.folder, "uploads"), words)
	if err != nil {
		t.Fatal(err)
	}
	h.Server = New(Options{
		Key: newKey(t), Devices: store, Activity: activity, Uploads: folder, Texts: words, Ports: h, Log: log,
		Codes:    &pairing.Codes{Payload: func() pairing.Payload { return pairing.Payload{} }, Send: func(int64, pairing.State) {}},
		Requests: &pairing.Requests{Send: func(pairing.Progress) {}},
		Changed:  func() {}, Delivered: func(string, string, any) {},
		Methods: Methods{Admin: []string{"settings.update"}, Desktop: []string{"remoteDesktop.grant"}, DesktopHere: []string{"remoteDesktop.grant"}},
	}, Facts{Host: protocol.Host{Name: "Studio", Platform: "darwin", Version: "1.0.0"}})
	device, _ := store.Add(devices.Device{PublicKey: base64.StdEncoding.EncodeToString(h.key.PublicKey().Bytes()),
		Name: "Phone", Kind: "ios", Platform: "ios", Model: "iPhone"}, nil)
	h.id = device.ID
	t.Cleanup(func() {
		h.Stop(protocol.Stopping)
		store.Flush()
		activity.Flush()
	})
	return h
}

func (h *host) Agent(context.Context, PortDevice) (*port.Port, error) {
	ours, theirs := net.Pipe()
	p := port.New(theirs)
	h.mu.Lock()
	h.ports[p] = true
	h.mu.Unlock()
	go func() {
		for {
			got, err := p.Read()
			if err != nil {
				h.mu.Lock()
				delete(h.ports, p)
				h.mu.Unlock()
				return
			}
			h.mu.Lock()
			h.asked = append(h.asked, string(got.Text))
			h.mu.Unlock()
			if m := read(got.Text); m.kind == "request" {
				h.answer(p, m)
			}
		}
	}()
	return port.New(ours), nil
}

func (h *host) none() (*port.Port, error) { return nil, io.ErrClosedPipe }

func (h *host) Terminals(context.Context, PortDevice) (*port.Port, error)       { return h.none() }
func (h *host) Phones(context.Context, PortDevice) (*port.Port, error)          { return h.none() }
func (h *host) Desktop(context.Context, PortDevice, string) (*port.Port, error) { return h.none() }

// tell has the agent host say something on every port.
func (h *host) tell(text string) {
	h.mu.Lock()
	var open []*port.Port
	for p := range h.ports {
		open = append(open, p)
	}
	h.mu.Unlock()
	for _, p := range open {
		p.Send(js.Value(text))
	}
}

func (h *host) openPorts() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.ports)
}

// wire is one end of a connection in memory. A write waits until the other side reads it.
type wire struct {
	in, out chan []byte
	ended   *ending
}

type ending struct {
	once sync.Once
	is   chan struct{}
}

func wires() (one, other wire) {
	a, b, ended := make(chan []byte), make(chan []byte), &ending{is: make(chan struct{})}
	return wire{a, b, ended}, wire{b, a, ended}
}

func (w wire) Read() ([]byte, error) {
	select {
	case message := <-w.in:
		return message, nil
	case <-w.ended.is:
		return nil, io.EOF
	}
}

func (w wire) Write(message []byte) error {
	select {
	case w.out <- bytes.Clone(message):
		return nil
	case <-w.ended.is:
		return io.ErrClosedPipe
	}
}

func (w wire) Close() error {
	w.ended.once.Do(func() { close(w.ended.is) })
	return nil
}

// device is the other side of a connection: what it got of the connection itself, and of its session.
type device struct {
	wire
	channel *channel.Channel
	// mute has it answer no pings, as one whose network is gone, and deaf has it read nothing.
	mute bool
	deaf chan struct{}

	mu    sync.Mutex
	own   []string
	got   []string
	bytes map[uint32][]byte
}

// dial connects with a key; nil when the host refuses the handshake.
func (h *host) dial(key *ecdh.PrivateKey, secret []byte, hello string) *device {
	h.t.Helper()
	ours, theirs := wires()
	go h.Serve(theirs, Origin{Path: Path{Via: Direct}})
	handshake, err := noise.New(noise.Options{Static: key, Remote: h.Key.PublicKey().Bytes(), Secret: secret})
	if err != nil {
		h.t.Fatal(err)
	}
	first, _ := handshake.Write(nil)
	ours.Write(first)
	reply, err := ours.Read()
	if err != nil {
		return nil
	}
	if _, err := handshake.Read(reply); err != nil {
		h.t.Fatal(err)
	}
	send, receive, _, _ := handshake.Split()
	d := &device{wire: ours, channel: channel.New(send, receive, ours.Write), deaf: make(chan struct{}), bytes: map[uint32][]byte{}}
	go d.listen()
	d.say(hello)
	return d
}

// hello is that of a device that speaks up to this version, with more fields.
func hello(version int, more string) string {
	return `{"type":"hello","protocol":{"min":1,"max":` + js.Stringify(version) +
		`},"client":{"kind":"ios","version":"1","platform":"ios"},"features":[]` + more + `}`
}

func (d *device) say(text string) error { return d.channel.SendText([]byte(text), channel.Normal) }

func (d *device) listen() {
	for {
		sealed, err := d.Read()
		if err != nil {
			return
		}
		select {
		case <-d.deaf:
			<-d.ended.is
			return
		default:
		}
		message, ok, err := d.channel.Receive(sealed)
		if err != nil {
			return
		}
		if !ok {
			continue
		}
		d.mu.Lock()
		kind, _ := message.Text.Fields("type")[0].String()
		switch text := string(message.Text); kind {
		case "":
			d.bytes[message.Stream] = append(d.bytes[message.Stream], message.Data...)
		case "ping":
			if !d.mute {
				go d.say(`{"type":"pong"}`)
			}
		case "welcome", "standby", "closing":
			d.own = append(d.own, text)
		default:
			d.got = append(d.got, text)
		}
		d.mu.Unlock()
	}
}

func (d *device) messages() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.got)
}

// said is the last message of the connection itself.
func (d *device) said() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.own) == 0 {
		return ""
	}
	return d.own[len(d.own)-1]
}

func (d *device) isWelcome() bool { return strings.HasPrefix(d.said(), `{"type":"welcome"`) }

func (d *device) token() string {
	token, _ := js.Value(d.said()).Fields("resume")[0].String()
	return token
}

func (d *device) isOver() bool {
	select {
	case <-d.ended.is:
		return true
	default:
		return false
	}
}

func closes(reason string) string { return js.Stringify(protocol.Close(reason)) }

// until waits for something that real time brings about.
func until(t *testing.T, what string, is func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !is(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("waited too long for " + what)
		}
	}
}
