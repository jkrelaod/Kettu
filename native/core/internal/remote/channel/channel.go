// Package channel carries messages over the ciphers a Noise handshake ends in. Each frame is one
// transport message: a byte of flags, the payload's length, the payload, and zeros up to one of a
// few sizes, so that a relay learns only those. A message too long for one frame spans several.
package channel

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/klauspost/compress/flate"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/noise"
)

const (
	// MaxMessage is the longest message, put together from its frames or inflated.
	MaxMessage = 32 << 20
	// BytesPerFrame is how much of a stream one frame carries.
	BytesPerFrame = maxPayload - streamID

	maxFrame     = noise.MaxMessage - noise.Overhead
	minFrame     = 256
	header       = 3
	maxPayload   = maxFrame - header
	streamID     = 4
	compressOver = 1024

	kinds        = 0b11
	text         = 0
	deflatedText = 1
	streamBytes  = 2
	rekey        = 0x40
	more         = 0x80

	rekeyBytes    = 1 << 30
	rekeyInterval = time.Hour
	// Level 5 makes text as short as zlib's default does, for less work.
	level = 5
	// keep is the longest buffer that is kept for the next message.
	keep = 256 << 10
)

var (
	errTooLong = errors.New("a channel message is longer than 32 MiB")
	errEnded   = errors.New("the channel has ended")
)

// Message is what the other side sent: JSON text, or bytes of a stream.
type Message struct {
	// Text is one JSON value, nil for bytes. Like Data it lies in the channel's own memory, and is
	// good until the next frame is read.
	Text   js.Value
	Stream uint32
	Data   []byte
}

// Channel is one side of a connection. Any number of goroutines send, and one reads.
type Channel struct {
	write func(frame []byte) error
	turns turns

	// What a sender uses in its turn.
	send       *noise.Cipher
	frame      []byte
	sentOnKey  int
	keySince   time.Time
	rekeyBytes int
	failed     error

	// What the reader uses.
	receive  *noise.Cipher
	partial  []byte
	kind     byte
	within   bool
	inflated []byte
}

// New begins a channel. write is given each transport message in turn and may not keep it; it
// blocks while the connection takes nothing, which is what holds the senders back.
func New(send, receive *noise.Cipher, write func(frame []byte) error) *Channel {
	return &Channel{write: write, send: send, receive: receive, rekeyBytes: rekeyBytes, keySince: time.Now()}
}

// Priority is which senders go first when several wait.
type Priority bool

const (
	Normal Priority = false
	// High is for pings: it passes the messages that wait, though not the one that is being sent.
	High Priority = true
)

var writers = sync.Pool{New: func() any {
	w, err := flate.NewWriter(nil, level)
	if err != nil {
		panic(err)
	}
	return &deflater{w: w}
}}

type deflater struct {
	w   *flate.Writer
	out bytes.Buffer
}

// SendText sends one JSON value, which the caller vouches for, and returns once its last frame is
// written. An error ends the channel.
func (c *Channel) SendText(value []byte, priority Priority) error {
	value = WholeCharacters(value)
	if len(value) > MaxMessage {
		return errTooLong
	}
	if len(value) <= compressOver {
		return c.transmit(text, nil, value, priority)
	}
	return deflate(value, func(short []byte) error { return c.transmit(deflatedText, nil, short, priority) })
}

// Deflated is a value compressed as long texts go.
func Deflated(value []byte) (short []byte) {
	deflate(value, func(out []byte) error { short = bytes.Clone(out); return nil })
	return short
}

// deflate compresses a value into memory that is used again after `use`.
func deflate(value []byte, use func(short []byte) error) error {
	d := writers.Get().(*deflater)
	defer func() {
		if d.out.Cap() > keep {
			d.out = bytes.Buffer{}
		}
		writers.Put(d)
	}()
	d.out.Reset()
	d.w.Reset(&d.out)
	d.w.Write(value) // Writing into memory does not fail.
	d.w.Close()
	return use(d.out.Bytes())
}

// SendBytes sends bytes of a stream, in one frame when they are BytesPerFrame or fewer.
func (c *Channel) SendBytes(stream uint32, data []byte) error {
	if streamID+len(data) > MaxMessage {
		return errTooLong
	}
	var id [streamID]byte
	binary.BigEndian.PutUint32(id[:], stream)
	return c.transmit(streamBytes, id[:], data, Normal)
}

// transmit writes the frames of one message: head, which fits into the first, and then body.
func (c *Channel) transmit(kind byte, head, body []byte, priority Priority) error {
	c.turns.take(priority)
	defer c.turns.pass()
	for {
		part := body[:min(len(body), maxPayload-len(head))]
		body = body[len(part):]
		flags := kind
		if len(body) > 0 {
			flags |= more
		}
		if err := c.writeFrame(flags, head, part); err != nil {
			return err
		}
		if len(body) == 0 {
			return nil
		}
		head = nil
	}
}

func (c *Channel) writeFrame(flags byte, head, part []byte) error {
	if c.failed != nil {
		return c.failed
	}
	length := len(head) + len(part)
	size := minFrame
	for size < header+length && size < maxFrame {
		size *= 2
	}
	size = min(size, maxFrame)
	if cap(c.frame) < size+noise.Overhead {
		c.frame = make([]byte, size+noise.Overhead)
	}
	frame := c.frame[:size]
	c.sentOnKey += size
	// The last frame on a key says so, and the other side changes its key once it has read it.
	last := c.sentOnKey >= c.rekeyBytes || time.Since(c.keySince) >= rekeyInterval
	if last {
		flags |= rekey
	}
	frame[0], frame[1], frame[2] = flags, byte(length>>8), byte(length)
	end := header + copy(frame[header:], head)
	end += copy(frame[end:], part)
	clear(frame[end:])
	sealed := c.send.Seal(frame[:0], frame, nil)
	if last {
		c.send.Rekey()
		c.sentOnKey, c.keySince = 0, time.Now()
	}
	// The nonce is spent, so the other side could read nothing behind a frame it did not get.
	c.failed = c.write(sealed)
	return c.failed
}

// Receive reads one transport message, which it may write over. ok is false while the message is
// not whole yet. An error ends the channel.
func (c *Channel) Receive(sealed []byte) (message Message, ok bool, err error) {
	frame, err := c.receive.Open(sealed[:0], sealed, nil)
	if err != nil {
		return Message{}, false, err
	}
	if len(frame) < header {
		return Message{}, false, errors.New("a channel frame is too short")
	}
	flags, end := frame[0], header+(int(frame[1])<<8|int(frame[2]))
	kind := flags & kinds
	if flags&^(kinds|rekey|more) != 0 || kind == kinds {
		return Message{}, false, fmt.Errorf("a channel frame has unknown flags %08b", flags)
	}
	if end > len(frame) {
		return Message{}, false, errors.New("the length of a channel frame is past the frame")
	}
	if !zeros(frame[end:]) {
		return Message{}, false, errors.New("the padding of a channel frame is not zero")
	}
	if flags&rekey != 0 {
		c.receive.Rekey()
	}
	if c.within && c.kind != kind {
		return Message{}, false, errors.New("a channel message changes its kind between frames")
	}
	body := frame[header:end]
	if c.within || flags&more != 0 {
		if len(c.partial)+len(body) > MaxMessage {
			return Message{}, false, errTooLong
		}
		c.partial = append(c.partial, body...)
		body = c.partial
	}
	if flags&more != 0 {
		c.within, c.kind = true, kind
		return Message{}, false, nil
	}
	c.within, c.partial = false, short(c.partial)
	message, err = c.decode(kind, body)
	return message, err == nil, err
}

func (c *Channel) decode(kind byte, body []byte) (Message, error) {
	if kind == streamBytes {
		if len(body) < streamID {
			return Message{}, errors.New("channel bytes have no stream")
		}
		return Message{Stream: binary.BigEndian.Uint32(body), Data: body[streamID:]}, nil
	}
	if kind == deflatedText {
		var err error
		if c.inflated, err = inflate(short(c.inflated), body); err != nil {
			return Message{}, err
		}
		body = c.inflated
	}
	if !utf8.Valid(body) {
		return Message{}, errors.New("a channel message is not UTF-8")
	}
	value, err := js.Parse(body)
	return Message{Text: value}, err
}

var readers = sync.Pool{New: func() any { return flate.NewReader(nil) }}

// inflate puts the inflated body into `into`, and stops as soon as it is longer than a message.
func inflate(into, body []byte) ([]byte, error) {
	r := readers.Get().(io.ReadCloser)
	defer readers.Put(r)
	if err := r.(flate.Resetter).Reset(bytes.NewReader(body), nil); err != nil {
		return into, err
	}
	out := bytes.NewBuffer(into)
	if _, err := out.ReadFrom(io.LimitReader(r, MaxMessage+1)); err != nil {
		return out.Bytes(), fmt.Errorf("a channel message does not inflate: %w", err)
	}
	if out.Len() > MaxMessage {
		return out.Bytes(), errTooLong
	}
	return out.Bytes(), nil
}

// short empties a buffer for the next message, and lets go of one that grew long.
func short(buffer []byte) []byte {
	if cap(buffer) > keep {
		return nil
	}
	return buffer[:0]
}

func zeros(b []byte) bool {
	for len(b) >= 8 {
		if binary.NativeEndian.Uint64(b) != 0 {
			return false
		}
		b = b[8:]
	}
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

// WholeCharacters writes half a character, which JSON.stringify gives as a lone \ud83d, as U+FFFD:
// strict readers such as those of the phone apps refuse it with everything else in the message.
func WholeCharacters(value []byte) []byte {
	if !bytes.Contains(value, []byte(`\ud`)) {
		return value
	}
	out := make([]byte, 0, len(value))
	for i := 0; i < len(value); i++ {
		if value[i] != '\\' || i+1 == len(value) {
			out = append(out, value[i])
			continue
		}
		if i+6 <= len(value) && value[i+1] == 'u' && value[i+2]|0x20 == 'd' && isHigh(value[i+3]) {
			out = append(out, "\uFFFD"...)
			i += 5
			continue
		}
		out = append(out, value[i], value[i+1])
		i++
	}
	return out
}

// isHigh tells the hexadecimal digits from 8 on, which the halves of characters have.
func isHigh(digit byte) bool {
	return digit == '8' || digit == '9' || (digit|0x20 >= 'a' && digit|0x20 <= 'f')
}

// turns lets one sender at a time write a whole message, in the order they came.
type turns struct {
	mu      sync.Mutex
	taken   bool
	waiting [2][]chan struct{}
}

func (t *turns) take(priority Priority) {
	t.mu.Lock()
	if !t.taken {
		t.taken = true
		t.mu.Unlock()
		return
	}
	mine, line := make(chan struct{}), &t.waiting[1]
	if priority == High {
		line = &t.waiting[0]
	}
	*line = append(*line, mine)
	t.mu.Unlock()
	<-mine
}

func (t *turns) pass() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for i := range t.waiting {
		if line := t.waiting[i]; len(line) > 0 {
			close(line[0])
			t.waiting[i] = line[1:]
			return
		}
	}
	t.taken = false
}
