// Package wire carries the messages of a channel over a stream or a WebSocket. Each is one message of
// Noise, so none is longer than noise.MaxMessage.
package wire

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/kettuai/kettu/native/core/internal/remote/noise"
)

var (
	errTooLong = errors.New("a message is longer than any of Noise")
	errText    = errors.New("the other side sent text")
)

// stream has each message follow its length in two bytes, as Noise frames them over TCP.
type stream struct {
	conn net.Conn
	in   *bufio.Reader
	// message is what was read last.
	message []byte
	head    [2]byte

	closed atomic.Bool
	// reading is held by the one who reads.
	reading sync.Mutex
}

// Stream is the wire over a connected socket, of which `read` was taken already.
func Stream(conn net.Conn, read io.Reader) interface {
	Read() ([]byte, error)
	Write(message []byte) error
	Close() error
} {
	return &stream{conn: conn, in: bufio.NewReader(read)}
}

func (s *stream) Read() ([]byte, error) {
	s.reading.Lock()
	defer s.reading.Unlock()
	if s.closed.Load() {
		return nil, net.ErrClosed
	}
	var head [2]byte
	if _, err := io.ReadFull(s.in, head[:]); err != nil {
		return nil, err
	}
	length := int(binary.BigEndian.Uint16(head[:]))
	s.message = sized(s.message, length)
	_, err := io.ReadFull(s.in, s.message)
	return s.message, err
}

// lastWords is how long the other side has to end a connection that this side ended.
const lastWords = 5 * time.Second

// sized is a buffer of this length, the same one when it is long enough.
func sized(buffer []byte, length int) []byte {
	if cap(buffer) < length {
		// What comes next is rarely of the same length, so that it grows in few steps.
		return make([]byte, length, max(length, min(2*cap(buffer), noise.MaxMessage), 1024))
	}
	return buffer[:length]
}

func (s *stream) Write(message []byte) error {
	if len(message) > noise.MaxMessage {
		return errTooLong
	}
	binary.BigEndian.PutUint16(s.head[:], uint16(len(message)))
	both := net.Buffers{s.head[:], message}
	_, err := both.WriteTo(s.conn)
	return err
}

// Close ends this side. A system that is sent something after a connection was closed has the other side
// lose what it did not read yet, such as why it ended, so that what still comes is taken for a while.
func (s *stream) Close() error {
	half, ok := s.conn.(interface{ CloseWrite() error })
	if !ok {
		return s.conn.Close()
	}
	if s.closed.Swap(true) {
		return nil
	}
	s.conn.SetDeadline(time.Unix(1, 0)) // It ends a Read and a Write under way.
	err := half.CloseWrite()
	go func() {
		s.reading.Lock()
		defer s.reading.Unlock()
		s.conn.SetReadDeadline(time.Now().Add(lastWords))
		io.Copy(io.Discard, s.conn)
		s.conn.Close()
	}()
	return err
}

// Socket is the wire over a WebSocket, whose binary messages are those of Noise.
type Socket struct {
	conn *websocket.Conn
	// relayed tells that text is a relay's own, and passed over.
	relayed bool
	message []byte
	closed  atomic.Bool
	// sending ends when a message that was under way at the close is given up.
	sending context.Context
	cut     context.CancelFunc
}

// goodbye is how long a message under way may take once the wire is closed.
const goodbye = time.Second

// WebSocket is the wire over an open WebSocket. One that comes through a relay may have text, which is
// the relay's own; on any other, text ends it.
func WebSocket(conn *websocket.Conn, relayed bool) *Socket {
	conn.SetReadLimit(noise.MaxMessage)
	s := &Socket{conn: conn, relayed: relayed}
	s.sending, s.cut = context.WithCancel(context.Background())
	return s
}

func (s *Socket) Read() ([]byte, error) {
	for {
		kind, from, err := s.conn.Reader(context.Background())
		if err != nil {
			return nil, err
		}
		s.message = s.message[:0]
		for err == nil {
			if len(s.message) == cap(s.message) {
				// One more than what was read, so that a message of that very length finds its end.
				s.message = append(make([]byte, 0, max(2*cap(s.message), 1024)), s.message...)
			}
			var n int
			n, err = from.Read(s.message[len(s.message):cap(s.message)])
			s.message = s.message[:len(s.message)+n]
		}
		switch {
		case err != io.EOF:
			return nil, err
		case s.closed.Load():
			return nil, net.ErrClosed
		case kind == websocket.MessageBinary:
			return s.message, nil
		case !s.relayed:
			go s.conn.Close(websocket.StatusUnsupportedData, "")
			return nil, errText
		}
	}
}

func (s *Socket) Write(message []byte) error {
	if len(message) > noise.MaxMessage {
		return errTooLong
	}
	if s.closed.Load() {
		return net.ErrClosed
	}
	return s.conn.Write(s.sending, websocket.MessageBinary, message)
}

// Close says goodbye, and waits neither for that nor for the other side. One that takes nothing any
// more is cut off.
func (s *Socket) Close() error {
	if !s.closed.Swap(true) {
		time.AfterFunc(goodbye, s.cut)
		go s.conn.Close(websocket.StatusNormalClosure, "")
	}
	return nil
}
