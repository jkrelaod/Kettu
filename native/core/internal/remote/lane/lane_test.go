package lane

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/channel"
	"github.com/kettuai/kettu/native/core/internal/remote/rpc"
	"github.com/kettuai/kettu/native/core/internal/remote/vectors"
)

// sent notes what a lane writes, as the vectors do.
type sent struct {
	mu   sync.Mutex
	list []string
	err  error
}

func (s *sent) add(text string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.list = append(s.list, text)
	return s.err
}

func (s *sent) SendText(value []byte, _ channel.Priority) error { return s.add(compact(value)) }

func (s *sent) SendBytes(stream uint32, data []byte) error {
	return s.add(fmt.Sprintf(`{"length":%d,"stream":%d}`, len(data), stream))
}

func (s *sent) take() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := s.list
	s.list = nil
	return list
}

// compact writes JSON with its names in order.
func compact(text []byte) string {
	var value any
	if err := json.Unmarshal(text, &value, js.Lenient); err != nil {
		return err.Error()
	}
	out, err := json.Marshal(value, json.Deterministic(true), js.Lenient)
	if err != nil {
		return err.Error()
	}
	return string(out)
}

func text(value js.Value) channel.Message { return channel.Message{Text: value} }

func TestVectors(t *testing.T) {
	var file struct {
		Valid   []js.Value
		Invalid []struct {
			Message js.Value
			Info    js.Value
		}
		Transcripts []struct {
			Name       string
			Window     int
			MaxStreams int `json:"maxStreams"`
			Refuse     bool
			Steps      []struct {
				In      js.Value
				InBytes *struct {
					Stream uint32
					Length int
				} `json:"inBytes"`
				Do     string
				Target Target
				Stream uint32
				Length int
				Out    []js.Value
			}
		}
	}
	vectors.Read(t, "data-lane", &file)
	for _, v := range file.Valid {
		m, invalid := parse(v)
		if invalid != nil {
			t.Errorf("%s is refused: %v", v, invalid)
		} else if got := compact(m.text()); got != compact(v) {
			t.Errorf("%s is read as %s", v, got)
		}
	}
	for _, v := range file.Invalid {
		_, invalid := parse(v.Message)
		if invalid == nil {
			t.Errorf("%s is taken", v.Message)
			continue
		}
		got, _ := json.Marshal(invalid)
		if compact(got) != compact(v.Info) {
			t.Errorf("%s gives %s, not %s", v.Message, got, v.Info)
		}
	}
	for _, v := range file.Transcripts {
		t.Run(v.Name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var mu sync.Mutex
				streams := map[uint32]*Stream{}
				add := func(s *Stream) { mu.Lock(); defer mu.Unlock(); streams[s.ID] = s }
				out := &sent{}
				m := New(Options{Channel: out, Window: v.Window, MaxStreams: v.MaxStreams, Incoming: func(i *Incoming) {
					if !v.Refuse {
						add(i.Accept())
					}
				}})
				for n, step := range v.Steps {
					stream := streams[step.Stream]
					switch {
					case step.In.Exists():
						m.Handle(text(step.In))
					case step.InBytes != nil:
						m.Handle(channel.Message{Stream: step.InBytes.Stream, Data: make([]byte, step.InBytes.Length)})
					case step.Do == "open":
						go func() {
							if s, err := m.Open(t.Context(), step.Target, nil); err == nil {
								add(s)
							}
						}()
					case step.Do == "write":
						go stream.Write(make([]byte, step.Length))
					case step.Do == "consume":
						go stream.Read(make([]byte, step.Length))
					case step.Do == "grant": // Nothing here asks for more than it has read.
						continue
					case step.Do == "end":
						go stream.CloseWrite()
					case step.Do == "cancel":
						stream.Cancel(nil)
					}
					synctest.Wait()
					want := []string{}
					for _, value := range step.Out {
						want = append(want, compact(value))
					}
					if got := out.take(); !slices.Equal(got, want) {
						t.Errorf("step %d sends %s, not %s", n, got, want)
					}
				}
				m.Close(&rpc.Error{Code: "unavailable", Message: "over"})
			})
		})
	}
}

// link joins two lanes, each message a copy as if it had crossed a network.
type link struct {
	to   *Mux
	line chan channel.Message
}

func (l *link) SendText(value []byte, _ channel.Priority) error {
	l.line <- text(bytes.Clone(value))
	return nil
}

func (l *link) SendBytes(stream uint32, data []byte) error {
	l.line <- channel.Message{Stream: stream, Data: bytes.Clone(data)}
	return nil
}

func (l *link) run() {
	for m := range l.line {
		l.to.Handle(m)
	}
}

func linked(t *testing.T, incoming func(*Incoming)) (device, host *Mux) {
	up, down := &link{line: make(chan channel.Message)}, &link{line: make(chan channel.Message)}
	device = New(Options{Channel: up, Initiator: true})
	host = New(Options{Channel: down, Incoming: incoming})
	up.to, down.to = host, device
	go up.run()
	go down.run()
	return device, host
}

func TestEchoes(t *testing.T) {
	device, host := linked(t, func(i *Incoming) {
		s := i.Accept()
		io.Copy(s, s)
		s.CloseWrite()
	})
	var all sync.WaitGroup
	for range 20 {
		all.Go(func() {
			s, err := device.Open(t.Context(), Target{Kind: "core", Service: "forward"}, js.Value(`{"port":1}`))
			if err != nil {
				t.Error(err)
				return
			}
			data := make([]byte, 3_000_000)
			rand.Read(data)
			go func() { s.Write(data); s.CloseWrite() }()
			if got, err := io.ReadAll(s); err != nil || !bytes.Equal(got, data) {
				t.Errorf("%d bytes come back (%v)", len(got), err)
			}
			<-s.Done()
			if err := s.Err(); err != nil {
				t.Error(err)
			}
		})
	}
	all.Wait()
	for _, m := range []*Mux{device, host} {
		m.mu.Lock()
		if len(m.streams)+len(m.incoming)+len(m.opening) > 0 {
			t.Error("streams are left")
		}
		m.mu.Unlock()
	}
}

func TestGivesUp(t *testing.T) {
	no := &rpc.Error{Code: "forbidden", Message: "No"}
	began, ended := make(chan *Stream), make(chan error)
	device, host := linked(t, func(i *Incoming) {
		if i.Target.Service == "sync" {
			i.Reject(no)
			return
		}
		s := i.Accept()
		began <- s
		_, err := io.Copy(io.Discard, s)
		ended <- err
	})
	if _, err := device.Open(t.Context(), Target{Kind: "core", Service: "sync"}, nil); err == nil || err.Error() != "No" {
		t.Error("a refused stream gives", err)
	}
	s, err := device.Open(t.Context(), Target{Kind: "core", Service: "ports"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	theirs := <-began
	blocked := make(chan error)
	go func() { _, err := theirs.Write(make([]byte, 2*DefaultWindow)); blocked <- err }()
	s.Cancel(no)
	for range 2 {
		select {
		case err = <-blocked:
		case err = <-ended:
		}
		if e, ok := errors.AsType[*rpc.Error](err); !ok || e.Code != "forbidden" {
			t.Errorf("a stream that was given up ends with %v", err)
		}
	}
	if _, err := s.Write([]byte("x")); err == nil {
		t.Error("a stream that was given up can be written")
	}

	s, _ = device.Open(t.Context(), Target{Kind: "core", Service: "ports"}, nil)
	<-began
	host.Close(no)
	if err := <-ended; err != error(no) {
		t.Errorf("a closed lane ends its streams with %v", err)
	}
	device.Close(no)
	if _, err := s.Read(make([]byte, 1)); err != error(no) {
		t.Errorf("a closed lane ends a read with %v", err)
	}
	if _, err := device.Open(t.Context(), Target{Kind: "core", Service: "ports"}, nil); err != error(no) {
		t.Errorf("a closed lane opens a stream with %v", err)
	}
}

func TestOpenEndsWithItsContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		out := &sent{}
		m := New(Options{Channel: out, Initiator: true})
		ctx, cancel := context.WithCancel(t.Context())
		go func() { synctest.Wait(); cancel() }()
		if _, err := m.Open(ctx, Target{Kind: "core", Service: "ports"}, nil); !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
		if _, err := m.Open(t.Context(), Target{Kind: "core", Service: "ports"}, nil); err == nil || err.Error() != "Timed out waiting for lane.ack" {
			t.Error(err)
		}
		got := out.take()
		want := []string{
			`{"stream":1,"type":"stream.cancel"}`,
			`{"error":{"code":"timeout","message":"Timed out waiting for lane.ack"},"stream":3,"type":"stream.cancel"}`,
		}
		if len(got) != 4 || got[1] != want[0] || got[3] != want[1] {
			t.Error(got)
		}
	})
}
