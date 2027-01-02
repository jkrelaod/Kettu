// Package port is the way to another host of this computer: a local socket that carries messages both
// ways, each as its length in four bytes, most significant first, and that much JSON. A message that
// holds binary values sets the top bit of its length. It is then the length of the JSON, an array of
// the message, with null for each of those values, and the paths to them, and then each value after
// its length.
package port

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"

	"github.com/kettuai/kettu/native/core/internal/js"
)

const (
	// mostMessage is beyond any message of a host, so a longer length means the other side is none.
	mostMessage = 256 << 20
	withParts   = 1 << 31
)

var (
	errTooLong = errors.New("a message of a host is too long")
	errBroken  = errors.New("the binary values of a message do not fit it")
)

// Message is what the other side sent. It belongs to whoever reads it.
type Message struct {
	// Text has null where a part belongs.
	Text  js.Value
	Parts []Part
}

// Part is a binary value of a message, and where it belongs.
type Part struct {
	At   js.Path
	Data []byte
}

// File is a binary value that is read only while it is sent.
type File struct {
	At   js.Path
	Size int64
	Data io.Reader
}

// Port is one end of a connection. Any number of goroutines send, and one reads.
type Port struct {
	conn io.ReadWriteCloser
	in   *bufio.Reader

	mu  sync.Mutex
	err error
}

// New is the port on a connection, which it closes.
func New(conn io.ReadWriteCloser) *Port {
	return &Port{conn: conn, in: bufio.NewReaderSize(conn, 16<<10)}
}

// Dial connects to the host at a socket's path or a named pipe. Hello, if there is one, is the first
// message, which says whom the port serves.
func Dial(ctx context.Context, address string, hello any) (*Port, error) {
	conn, err := dial(ctx, address)
	if err != nil {
		return nil, err
	}
	p := New(conn)
	if hello != nil {
		if err := p.Send(js.Value(js.Stringify(hello))); err != nil {
			p.Close()
			return nil, err
		}
	}
	return p, nil
}

// Read is the next message. The hosts write valid JSON, so it is not looked through here.
func (p *Port) Read() (Message, error) {
	length, err := p.length()
	if err != nil {
		return Message{}, err
	}
	if length&withParts == 0 {
		text, err := p.take(length)
		return Message{Text: text}, err
	}
	left := length &^ withParts
	take := func() ([]byte, error) {
		size, err := p.length()
		if err != nil {
			return nil, err
		}
		if left < 4 || size > left-4 {
			return nil, errBroken
		}
		left -= 4 + size
		return p.take(size)
	}
	text, err := take()
	if err != nil {
		return Message{}, err
	}
	both := js.Value(text).Array()
	if len(both) != 2 || !both[1].IsArray() {
		return Message{}, errBroken
	}
	m := Message{Text: both[0]}
	for _, written := range both[1].Array() {
		at, ok := written.Path()
		if place := m.Text.At(at...); !ok || !place.Exists() || !place.IsNull() {
			return Message{}, errBroken
		}
		data, err := take()
		if err != nil {
			return Message{}, err
		}
		m.Parts = append(m.Parts, Part{at, data})
	}
	if left != 0 {
		return Message{}, errBroken
	}
	return m, nil
}

func (p *Port) length() (uint32, error) {
	var written [4]byte
	_, err := io.ReadFull(p.in, written[:])
	return binary.BigEndian.Uint32(written[:]), err
}

func (p *Port) take(size uint32) ([]byte, error) {
	if size > mostMessage {
		return nil, errTooLong
	}
	data := make([]byte, size)
	_, err := io.ReadFull(p.in, data)
	return data, err
}

// Send sends one JSON value. It blocks while the other side takes nothing, and the port is of no use
// after an error.
func (p *Port) Send(text js.Value) error {
	return p.write(net.Buffers{binary.BigEndian.AppendUint32(nil, uint32(len(text))), text}, nil)
}

// SendFiles sends a JSON value that has null where each of the files belongs.
func (p *Port) SendFiles(text js.Value, files []File) error {
	paths := make([]js.Path, len(files))
	size := int64(4)
	for i, file := range files {
		paths[i] = file.At
		size += 4 + file.Size
	}
	head := append(append(append([]byte{'['}, text...), ','), js.Stringify(paths)...)
	head = append(head, ']')
	if size += int64(len(head)); size > mostMessage {
		return errTooLong
	}
	lengths := binary.BigEndian.AppendUint32(nil, uint32(size)|withParts)
	lengths = binary.BigEndian.AppendUint32(lengths, uint32(len(head)))
	return p.write(net.Buffers{lengths, head}, files)
}

func (p *Port) write(head net.Buffers, files []File) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return p.err
	}
	if _, p.err = head.WriteTo(p.conn); p.err != nil {
		return p.err
	}
	for _, file := range files {
		if _, p.err = p.conn.Write(binary.BigEndian.AppendUint32(nil, uint32(file.Size))); p.err != nil {
			return p.err
		}
		// A file that ends early leaves the other side waiting for what was announced.
		if _, p.err = io.CopyN(p.conn, file.Data, file.Size); p.err != nil {
			p.conn.Close()
			return p.err
		}
	}
	return nil
}

// Close ends both ways. Whoever reads or sends gets an error.
func (p *Port) Close() error { return p.conn.Close() }

// Filled is the message's text with something written in place of each part.
func (m Message) Filled(written func(part Part) js.Value) js.Value {
	text := m.Text
	for _, part := range m.Parts {
		text, _ = text.Put(part.At, written(part)) // Each path leads to a null, as Read saw.
	}
	return text
}
