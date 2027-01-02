package transfer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/channel"
	"github.com/kettuai/kettu/native/core/internal/remote/devices"
	"github.com/kettuai/kettu/native/core/internal/remote/lane"
	"github.com/kettuai/kettu/native/core/internal/remote/rpc"
	"github.com/kettuai/kettu/native/core/internal/remote/texts"
)

// bench is a service with the folders of a test, and the lane of a device that uses it.
type bench struct {
	*Service
	t      *testing.T
	folder string
	device devices.Device
	lane   *lane.Mux

	mu       sync.Mutex
	settings Inbox
	got      []Received
	logs     []string
}

func start(t *testing.T) *bench {
	t.Helper()
	folder, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	b := &bench{t: t, folder: folder, device: devices.Device{ID: "d1", Name: "Phone"}}
	b.settings.Folder = b.path("inbox")
	b.Service = &Service{
		Texts:    &texts.Texts{},
		Inbox:    func() Inbox { b.mu.Lock(); defer b.mu.Unlock(); return b.settings },
		Received: func(file Received) { b.mu.Lock(); defer b.mu.Unlock(); b.got = append(b.got, file) },
		Log:      func(_, text string) { b.mu.Lock(); defer b.mu.Unlock(); b.logs = append(b.logs, text) },
	}
	b.lane = b.connect(func() devices.Device { return b.device })
	return b
}

// connect is the lane of a device, as the device has it.
func (b *bench) connect(who func() devices.Device) *lane.Mux {
	up, down := make(pipe, 4096), make(pipe, 4096)
	ours := lane.New(lane.Options{Channel: up, Initiator: true})
	theirs := lane.New(lane.Options{Channel: down, Incoming: func(asked *lane.Incoming) {
		if asked.Target.Service == "inbox" {
			b.Drop(asked, who())
		} else {
			b.Files(asked, who())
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

func (b *bench) path(parts ...string) string {
	return filepath.Join(b.folder, filepath.Join(parts...))
}

// write makes a file in the folder of the test, and those it lies in.
func (b *bench) write(name, text string) string {
	b.t.Helper()
	path := b.path(filepath.FromSlash(name))
	b.must(os.MkdirAll(filepath.Dir(path), 0o777))
	b.must(os.WriteFile(path, []byte(text), 0o666))
	return path
}

// link makes a link, for which Windows asks rights that not everybody has.
func (b *bench) link(to, name string) {
	b.t.Helper()
	path := b.path(filepath.FromSlash(name))
	b.must(os.MkdirAll(filepath.Dir(path), 0o777))
	if err := os.Symlink(to, path); err != nil {
		if runtime.GOOS == "windows" {
			b.t.Skip("this computer makes no links")
		}
		b.t.Fatal(err)
	}
}

func (b *bench) must(err error) {
	b.t.Helper()
	if err != nil {
		b.t.Fatal(err)
	}
}

// has compares what is in a folder with its files as "name: text".
func (b *bench) has(folder string, want ...string) {
	b.t.Helper()
	var got []string
	items, _ := os.ReadDir(b.path(folder))
	for _, item := range items {
		data, _ := os.ReadFile(b.path(folder, item.Name()))
		got = append(got, item.Name()+": "+string(data))
	}
	slices.Sort(want)
	slices.Sort(got)
	if !slices.Equal(got, want) {
		b.t.Errorf("%s has %q, not %q", folder, got, want)
	}
}

// open asks for a stream.
func (b *bench) open(on *lane.Mux, service string, meta map[string]any) (*lane.Stream, error) {
	return on.Open(b.t.Context(), lane.Target{Kind: "core", Service: service}, js.Value(js.Stringify(meta)))
}

// read has a service answer, and gives its first line and the bytes behind that, or why there are none.
func (b *bench) read(meta map[string]any) (line js.Value, data []byte, err error) {
	b.t.Helper()
	stream, err := b.open(b.lane, "file-transfer", meta)
	if err != nil {
		return nil, nil, err
	}
	all, err := io.ReadAll(stream)
	line, data, _ = bytes.Cut(all, []byte("\n"))
	return line, data, err
}

// send offers a file and sends its bytes once they are wanted. It gives the lines of the answer.
func (b *bench) send(service string, meta map[string]any, data string) []js.Value {
	b.t.Helper()
	stream, err := b.open(b.lane, service, meta)
	if err != nil {
		return []js.Value{js.Value(js.Stringify(err.Error()))}
	}
	line := b.line(stream)
	lines := []js.Value{line}
	if line.Fields("ok")[0].IsTrue() {
		from, _ := line.Fields("resumeOffset")[0].SafeInteger()
		if _, err := stream.Write([]byte(data[from:])); err == nil {
			stream.CloseWrite()
		}
		lines = append(lines, b.line(stream))
	}
	return lines
}

// line reads the next line of a stream.
func (b *bench) line(stream *lane.Stream) js.Value {
	b.t.Helper()
	var line []byte
	for one := make([]byte, 1); ; {
		n, err := stream.Read(one)
		if n == 1 && one[0] == '\n' || err != nil {
			return line
		}
		line = append(line, one[:n]...)
	}
}

func sum(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// says compares a line with its JSON, where "*" stands for any value.
func says(t *testing.T, got js.Value, want string) {
	t.Helper()
	var a, b map[string]any
	json.Unmarshal(got, &a, js.Lenient)
	if err := json.Unmarshal([]byte(want), &b, js.Lenient); err != nil {
		t.Fatal(err)
	}
	for name, value := range b {
		if _, there := a[name]; there && value == "*" {
			b[name] = a[name]
		}
	}
	if fmt.Sprint(a) != fmt.Sprint(b) {
		t.Errorf("says %s, not %s", got, want)
	}
}

// refuses compares an error with its code and text.
func refuses(t *testing.T, err error, want string) {
	t.Helper()
	failed, ok := err.(*rpc.Error)
	if !ok || failed.Code+": "+failed.Message != want {
		t.Errorf("fails with %v, not %s", err, want)
	}
}

func until(t *testing.T, what string, is func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !is(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("waited too long for " + what)
		}
	}
}

func answer(taken bool) func(context.Context, Offer, devices.Device) bool {
	return func(context.Context, Offer, devices.Device) bool { return taken }
}

func long(text string, n int) string { return strings.Repeat(text, n) }
