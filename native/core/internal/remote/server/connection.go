package server

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/channel"
	"github.com/kettuai/kettu/native/core/internal/remote/protocol"
)

const (
	// closingTime is how long a connection may take to say why it ends.
	closingTime = 5 * time.Second
	// lateAnswer is how old a ping is whose answer times nothing any more.
	lateAnswer = 15 * time.Second
)

var errClosing = errors.New("the connection is closing")

// Transport carries whole messages between a device and this host.
type Transport interface {
	// Read is the next message, which is good until the one after it is read and may be written over.
	Read() ([]byte, error)
	// Write sends a message, which it may not keep. It blocks while the other side takes nothing.
	Write(message []byte) error
	// Close ends both ways at once. A Read or a Write under way returns.
	Close() error
}

// connection is one connection of a device. The goroutine that serves it reads, and handles each
// message before the next one.
type connection struct {
	server    *Server
	origin    Origin
	transport Transport
	// ctx ends with the connection, which end brings about.
	ctx context.Context
	end context.CancelFunc

	// ahead is the next message while it is read beside waiting for something else.
	ahead chan incoming

	// hello is what the device said of itself, set before the connection has a session.
	hello *protocol.Hello

	mu sync.Mutex
	// channel is there from the handshake on, and device once it is known.
	channel *channel.Channel
	device  string
	closing bool
	session *session

	// pings tells that both sides ask each other whether they are still there.
	pings atomic.Bool
	// ask has a ping or a pong sent, which whoever asks for it need not wait for.
	ask chan string
	// began is what the times below count from, in nanoseconds. asked is when the last ping went that
	// was not answered, or 0.
	began        time.Time
	heard, asked atomic.Int64
	// rtt is the last round trip in milliseconds, or -1.
	rtt     atomic.Int64
	in, out atomic.Int64
}

type incoming struct {
	message channel.Message
	err     error
}

// Serve takes a device's connection and returns once it is over.
func (s *Server) Serve(transport Transport, from Origin) {
	c := &connection{server: s, origin: from.known(), transport: transport, ask: make(chan string, 2), began: time.Now()}
	c.rtt.Store(-1)
	// The connection outlives the server for as long as it takes to say why it ends.
	c.ctx, c.end = context.WithCancel(context.Background())
	context.AfterFunc(c.ctx, func() { transport.Close() })
	s.mu.Lock()
	stopped := s.ctx.Err() != nil
	if !stopped {
		s.connections[c] = true
	}
	s.mu.Unlock()
	if !stopped {
		c.serve()
	}
	c.end()
	s.mu.Lock()
	delete(s.connections, c)
	s.mu.Unlock()
}

func (c *connection) deviceID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.device
}

func (c *connection) write(frame []byte) error {
	c.out.Add(int64(len(frame)))
	return c.transport.Write(frame)
}

// say sends a message of the connection's own, which no other one waits for.
func (c *connection) say(message any) error {
	return c.channel.SendText([]byte(js.Stringify(message)), channel.Normal)
}

// close tells the device why, once there is a channel, and ends the connection. It returns once that
// is done.
func (c *connection) close(reason string) { c.closeAs(reason, channel.Normal) }

func (c *connection) closeAs(reason string, priority channel.Priority) {
	c.mu.Lock()
	first, told := !c.closing, c.channel != nil
	c.closing = true
	c.mu.Unlock()
	if first {
		if told {
			late := time.AfterFunc(closingTime, c.end)
			c.channel.SendText([]byte(js.Stringify(protocol.Close(reason))), priority)
			late.Stop()
		}
		c.end()
	}
	<-c.ctx.Done()
}

func (c *connection) isClosing() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closing
}

// next reads the next message that is not the connection's own.
func (c *connection) next() (channel.Message, error) {
	for {
		sealed, err := c.transport.Read()
		if err != nil {
			return channel.Message{}, err
		}
		c.in.Add(int64(len(sealed)))
		c.heard.Store(int64(time.Since(c.began)))
		message, whole, err := c.channel.Receive(sealed)
		if err != nil {
			return channel.Message{}, err
		}
		if !whole || c.isClosing() || c.pings.Load() && message.Text != nil && c.isPing(message.Text) {
			continue
		}
		return message, nil
	}
}

func (c *connection) read() (channel.Message, error) {
	if c.ahead == nil {
		return c.next()
	}
	in := <-c.ahead
	c.ahead = nil
	return in.message, in.err
}

// readText reads on to the next JSON message. Before its welcome a device has no bytes to send.
func (c *connection) readText() (js.Value, error) {
	for {
		message, err := c.read()
		if err != nil || message.Text != nil {
			return message.Text, err
		}
	}
}

// wait returns what comes on a channel. Meanwhile the device may leave, but say nothing that `may`
// does not take.
func wait[T any](c *connection, result <-chan T, may func(message js.Value) bool) (value T, err error) {
	for {
		if c.ahead == nil {
			ahead := make(chan incoming, 1)
			go func() {
				message, err := c.next()
				ahead <- incoming{message, err}
			}()
			c.ahead = ahead
		}
		select {
		case value = <-result:
			if c.isClosing() {
				err = errClosing
			}
			return value, err
		case in := <-c.ahead:
			c.ahead = nil
			if in.err != nil {
				return value, in.err
			}
			if in.message.Text != nil && !may(in.message.Text) {
				c.close(protocol.Invalid)
				return value, errClosing
			}
		}
	}
}

// isPing handles a ping or its answer. Both belong to the connection, so a session never hears of them.
func (c *connection) isPing(message js.Value) bool {
	switch kind, _ := message.Fields("type")[0].String(); kind {
	case "ping":
		c.send("pong")
	case "pong":
		if asked := c.asked.Swap(0); asked != 0 {
			if took := time.Since(c.began) - time.Duration(asked); took <= lateAnswer {
				c.rtt.Store(took.Milliseconds())
				c.server.report()
			}
		}
	default:
		return false
	}
	return true
}

func (c *connection) send(ping string) {
	select {
	case c.ask <- ping:
	default: // As many wait to be written as the other side needs to hear.
	}
}

// keep asks a device that says nothing for a while whether it is still there, and ends the connection
// when it does not answer, as if the network had gone.
func (c *connection) keep() {
	if c.pings.Swap(true) {
		return
	}
	go func() {
		for {
			select {
			case ping := <-c.ask:
				if c.channel.SendText([]byte(`{"type":"`+ping+`"}`), channel.High) != nil {
					return
				}
			case <-c.ctx.Done():
				return
			}
		}
	}()
	time.AfterFunc(c.server.Times.Quiet, func() { c.listen(0) })
}

// listen looks whether the device said something lately. asked is when the ping went whose answer is
// waited for, or 0.
func (c *connection) listen(asked time.Duration) {
	if c.ctx.Err() != nil {
		return
	}
	quiet, silent := c.server.Times.Quiet, c.server.Times.Silent
	now, heard := time.Since(c.began), time.Duration(c.heard.Load())
	wait := silent
	switch {
	case asked != 0 && heard < asked:
		if wait = asked + silent - now; wait <= 0 {
			c.server.Log("info", "Device "+c.deviceID()+" stopped answering")
			c.end()
			return
		}
	case now < heard+quiet:
		asked, wait = 0, heard+quiet-now
	default:
		asked = now
		c.ping()
	}
	time.AfterFunc(wait, func() { c.listen(asked) })
}

// ping asks for an answer, whose time is noted.
func (c *connection) ping() {
	c.asked.Store(max(1, int64(time.Since(c.began))))
	c.send("ping")
}

// probe times a round trip, unless one is being timed.
func (c *connection) probe() {
	asked := c.asked.Load()
	if c.pings.Load() && (asked == 0 || time.Since(c.began)-time.Duration(asked) >= lateAnswer) {
		c.ping()
	}
}
