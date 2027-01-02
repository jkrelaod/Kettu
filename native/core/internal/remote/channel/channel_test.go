package channel

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/noise"
	"github.com/kettuai/kettu/native/core/internal/remote/vectors"
)

type message struct {
	Text   *string
	Stream uint32
	Data   *vectors.Hex
	Fill   byte
	Length int
}

func (m message) bytes() []byte {
	if m.Data != nil {
		return *m.Data
	}
	return bytes.Repeat([]byte{m.Fill}, m.Length)
}

type file struct {
	Key  vectors.Hex
	Sent []struct {
		Name       string
		RekeyBytes int `json:"rekeyBytes"`
		Messages   []message
		Frames     []js.Value
	}
	Received, Refused []struct {
		Name     string
		Messages []message
		Frames   []vectors.Hex
	}
}

func TestVectors(t *testing.T) {
	var file file
	vectors.Read(t, "channel", &file)
	for _, v := range file.Sent {
		t.Run("writes "+v.Name, func(t *testing.T) {
			var got []string
			c := New(noise.NewCipher(file.Key), nil, func(frame []byte) error {
				if len(frame) <= 512 {
					got = append(got, fmt.Sprintf(`"%x"`, frame))
				} else {
					got = append(got, fmt.Sprintf(`{"length":%d,"sha256":"%x"}`, len(frame), sha256.Sum256(frame)))
				}
				return nil
			})
			if v.RekeyBytes > 0 {
				c.rekeyBytes = v.RekeyBytes
			}
			for _, m := range v.Messages {
				err := errors.ErrUnsupported
				if m.Text != nil {
					err = c.SendText([]byte(*m.Text), Normal)
				} else {
					err = c.SendBytes(m.Stream, m.bytes())
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			if len(got) != len(v.Frames) {
				t.Fatalf("%d frames, not %d", len(got), len(v.Frames))
			}
			for i, want := range v.Frames {
				var compact any
				json.Unmarshal(want, &compact)
				if text := js.Stringify(compact); got[i] != text {
					t.Errorf("frame %d is %s, not %s", i, got[i], text)
				}
			}
		})
	}
	read := func(frames []vectors.Hex) (got []string, err error) {
		c, other := New(nil, noise.NewCipher(file.Key), nil), noise.NewCipher(file.Key)
		for _, frame := range frames {
			m, ok, err := c.Receive(other.Seal(nil, frame, nil))
			if err != nil {
				return got, err
			}
			if ok {
				got = append(got, string(m.Text))
			}
		}
		return got, nil
	}
	for _, v := range file.Received {
		t.Run("reads "+v.Name, func(t *testing.T) {
			got, err := read(v.Frames)
			if err != nil || len(got) != len(v.Messages) {
				t.Fatalf("reads %q (%v)", got, err)
			}
			for i, m := range v.Messages {
				if got[i] != *m.Text {
					t.Errorf("message %d is %q, not %q", i, got[i], *m.Text)
				}
			}
		})
	}
	for _, v := range file.Refused {
		t.Run("ends at "+v.Name, func(t *testing.T) {
			if got, err := read(v.Frames); err == nil || len(got) > 0 {
				t.Errorf("reads %q (%v)", got, err)
			}
		})
	}
}

// pair is two sides, where whatever one sends the other reads, and what it read.
func pair(t *testing.T, rekeyBytes int) (c *Channel, got *[]string) {
	key := make([]byte, 32)
	rand.Read(key)
	got = new([]string)
	other := New(nil, noise.NewCipher(key), nil)
	c = New(noise.NewCipher(key), nil, func(frame []byte) error {
		m, ok, err := other.Receive(bytes.Clone(frame))
		if err != nil {
			t.Error(err)
		}
		if ok && m.Text != nil {
			*got = append(*got, string(m.Text))
		} else if ok {
			*got = append(*got, fmt.Sprintf("%d:%x", m.Stream, sha256.Sum256(m.Data)))
		}
		return err
	})
	c.rekeyBytes = rekeyBytes
	return c, got
}

func TestPassesMessagesOn(t *testing.T) {
	c, got := pair(t, 100_000)
	var want []string
	for _, length := range []int{0, 1, 1000, 1023, 1024, 5000, 65_535, 300_000, 3_000_000} {
		noise := make([]byte, length/2)
		rand.Read(noise)
		for _, text := range []string{`"` + strings.Repeat("a", length) + `"`, `"` + hex.EncodeToString(noise) + `"`} {
			if err := c.SendText([]byte(text), Normal); err != nil {
				t.Fatal(err)
			}
			want = append(want, text)
		}
		if err := c.SendBytes(9, noise); err != nil {
			t.Fatal(err)
		}
		want = append(want, fmt.Sprintf("9:%x", sha256.Sum256(noise)))
	}
	if fmt.Sprint(*got) != fmt.Sprint(want) {
		t.Error("the messages differ")
	}
}

func TestEndsWhenTooLong(t *testing.T) {
	key := make([]byte, 32)
	var frames [][]byte
	c := New(noise.NewCipher(key), nil, func(frame []byte) error { frames = append(frames, bytes.Clone(frame)); return nil })
	if err := c.SendText(bytes.Repeat([]byte(" "), MaxMessage+1), Normal); err != errTooLong {
		t.Fatal(err)
	}
	// A short frame that inflates to more than a message holds.
	d := writers.New().(*deflater)
	d.w.Reset(&d.out)
	d.w.Write(make([]byte, MaxMessage+1))
	d.w.Close()
	if err := c.transmit(deflatedText, nil, d.out.Bytes(), Normal); err != nil {
		t.Fatal(err)
	}
	other := New(nil, noise.NewCipher(key), nil)
	var err error
	for _, frame := range frames {
		if _, _, err = other.Receive(frame); err != nil {
			break
		}
	}
	if err != errTooLong {
		t.Errorf("ends with %v", err)
	}
}

func TestPriority(t *testing.T) {
	key := make([]byte, 32)
	other := New(nil, noise.NewCipher(key), nil)
	writing, goOn := make(chan bool), make(chan bool)
	var got []string
	c := New(noise.NewCipher(key), nil, func(frame []byte) error {
		writing <- true
		<-goOn
		if m, ok, _ := other.Receive(bytes.Clone(frame)); ok && m.Text != nil {
			got = append(got, string(m.Text))
		} else if ok {
			got = append(got, "bytes")
		}
		return nil
	})
	var all sync.WaitGroup
	wait := func(high, normal int) {
		for done := false; !done; {
			c.turns.mu.Lock()
			done = len(c.turns.waiting[0]) == high && len(c.turns.waiting[1]) == normal
			c.turns.mu.Unlock()
		}
	}
	all.Go(func() { c.SendBytes(1, make([]byte, 2*BytesPerFrame)) })
	<-writing
	for i := range 2 {
		all.Go(func() { c.SendText(fmt.Append(nil, i), Normal) })
		wait(0, i+1)
	}
	all.Go(func() { c.SendText([]byte(`"ping"`), High) })
	wait(1, 2)
	goOn <- true
	for range 4 { // The rest of the bytes, and the three that waited.
		<-writing
		goOn <- true
	}
	all.Wait()
	if fmt.Sprint(got) != `[bytes "ping" 0 1]` {
		t.Error("the order is", got)
	}
}

func TestEndsWithTheConnection(t *testing.T) {
	gone := errors.New("gone")
	c := New(noise.NewCipher(make([]byte, 32)), nil, func([]byte) error { return gone })
	for range 2 {
		if err := c.SendText([]byte("1"), Normal); err != gone {
			t.Errorf("sending gives %v", err)
		}
	}
}

func BenchmarkSend(b *testing.B) {
	c := New(noise.NewCipher(make([]byte, 32)), nil, func([]byte) error { return nil })
	for _, size := range []int{300, 3000, 60_000} {
		text := []byte(`"` + strings.Repeat("some words that come again ", size/27) + `"`)
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(text)))
			for b.Loop() {
				c.SendText(text, Normal)
			}
		})
	}
	data := make([]byte, BytesPerFrame)
	b.Run("bytes", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(BytesPerFrame)
		for b.Loop() {
			c.SendBytes(1, data)
		}
	})
}
