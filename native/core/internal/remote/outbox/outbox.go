// Package outbox holds what the host sends one device, in order. A device of version 2 acknowledges
// what it applied: each message is numbered as it is written and kept until then, so the connection
// that takes a session over gets again what the last one may have lost. Past a window of messages
// not acknowledged the rest wait. Of those, patches merge, go at the pace the device asks for, and
// are dropped once too much waits, the device told to fetch its sessions again; and what is small
// passes what is long where the order between them means nothing.
package outbox

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/channel"
	"github.com/kettuai/kettu/native/core/internal/remote/rpc"
)

// ErrTooLong is for a message no channel carries.
var ErrTooLong = errors.New("a message is longer than 32 MiB")

var errEnded = errors.New("the session has ended")

// Channel is what the messages are written to.
type Channel interface {
	SendText(value []byte, priority channel.Priority) error
	SendBytes(stream uint32, data []byte) error
}

// Options are how an outbox serves its device.
type Options struct {
	// Acks is set for a device that acknowledges what it applied, as from version 2.
	Acks bool
	// Behind is called when the device cannot keep up at all, and Dropped with how many messages went
	// for one that fell behind. Neither may block.
	Behind  func()
	Dropped func(count int)
	// Written is told when a message was written for the first time.
	Written func(Timing)
}

// Timing is how long a message took to be written.
type Timing struct {
	Trace
	Queued, Began, Written time.Time
	// Ahead is how many bytes waited before it, and Merged how many messages it stood for.
	Ahead, Bytes, Merged int
}

// Outbox takes messages from any number of goroutines, and Run writes them.
type Outbox struct {
	options Options

	mu      sync.Mutex
	line    *line
	running bool
	closed  bool
	writing int
	// ready tells Run that something may have come to be written.
	ready chan struct{}
	// moved is closed when what someone waits for may have happened, if anyone waits.
	moved chan struct{}
}

// New is an empty outbox, which keeps what it is given until Run has a channel for it.
func New(options Options) *Outbox {
	return &Outbox{options: options, line: newLine(options.Acks, usual), ready: make(chan struct{}, 1)}
}

// Send sends an event, or a message of the connection's own.
func (o *Outbox) Send(text js.Value) error { return o.add(read(text)) }

// Pass sends the answer to a request as another host wrote it, with the result that is in it, if any.
func (o *Outbox) Pass(text, result js.Value, trace Trace) error {
	return o.add(answerTo(text, result, trace))
}

// Answer sends what a request gave.
func (o *Outbox) Answer(id int64, result js.Value, trace Trace) error {
	if !result.Exists() {
		result = js.Value("null")
	}
	text := make([]byte, 0, len(result)+64)
	text = fmt.Appendf(text, `{"type":"response","id":%d,"result":`, id)
	return o.add(answerTo(append(append(text, result...), '}'), result, trace))
}

// Fail sends why a request failed, without what is meant for the log.
func (o *Outbox) Fail(id int64, failed *rpc.Error, trace Trace) error {
	trace.Error = failed.Code
	text := fmt.Appendf(nil, `{"type":"error","id":%d,"error":%s}`, id, wire(failed))
	return o.add(answerTo(text, nil, trace))
}

// AnswerStream says that the result of a request comes as JSON in a stream, which begins after it.
// encoding is empty for JSON as it is.
func (o *Outbox) AnswerStream(id int64, stream uint32, size int, encoding string, trace Trace) error {
	text := fmt.Appendf(nil, `{"type":"response.stream","id":%d,"stream":%d,"size":%d`, id, stream, size)
	if encoding != "" {
		text = fmt.Appendf(text, `,"encoding":%s`, js.Stringify(encoding))
	}
	e := answerTo(append(text, '}'), nil, trace)
	e.stream = stream
	return o.add(e)
}

// EndStream sends that a stream is whole, or why it is not.
func (o *Outbox) EndStream(stream uint32, failed *rpc.Error) error {
	text := fmt.Appendf(nil, `{"type":"stream.end","stream":%d}`, stream)
	if failed != nil {
		text = fmt.Appendf(nil, `{"type":"stream.cancel","stream":%d,"error":%s}`, stream, wire(failed))
	}
	return o.add(read(text))
}

func wire(e *rpc.Error) string {
	return js.Stringify(rpc.Error{Code: e.Code, Message: e.Message, Data: e.Data})
}

// SendBytes sends bytes of a stream, which it keeps, once less than `most` bytes of streams are on
// their way.
func (o *Outbox) SendBytes(ctx context.Context, stream uint32, data []byte, most int) error {
	if err := o.wait(ctx, func() bool { return o.line.streamed <= most }); err != nil {
		return err
	}
	return o.add(&entry{data: data, stream: stream, size: len(data)})
}

func (o *Outbox) add(e *entry) error {
	if e.size > channel.MaxMessage {
		return ErrTooLong
	}
	e.queued = time.Now()
	if e.trace.Name != "" && e.trace.Started.IsZero() {
		e.trace.Started = e.queued
	}
	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		return errEnded
	}
	e.ahead = o.line.waitingBytes + o.writing
	dropped, behind := o.line.add(e)
	o.mu.Unlock()
	if dropped > 0 {
		o.options.Dropped(dropped)
	}
	if behind {
		o.options.Behind()
	}
	o.wake()
	return nil
}

func (o *Outbox) wake() {
	select {
	case o.ready <- struct{}{}:
	default:
	}
}

// Resumes tells whether a connection whose device has the first `received` messages can take over.
func (o *Outbox) Resumes(received int64) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.line.resumes(received)
}

// Ack is told that the device applied the first `received` messages.
func (o *Outbox) Ack(received int64) {
	o.mu.Lock()
	freed := o.line.ack(received)
	if freed {
		o.move()
	}
	o.mu.Unlock()
	if freed {
		o.wake()
	}
}

// Pace has patches go at most once in this time; 0 sends them as they come. It returns what it took.
func (o *Outbox) Pace(pace time.Duration) time.Duration {
	o.mu.Lock()
	o.line.pace = min(maxPace, max(0, pace))
	pace = o.line.pace
	o.mu.Unlock()
	o.wake()
	return pace
}

// Run writes to a channel until that fails or ctx ends, first again what was written after the
// `received` messages the device has. Only one runs at a time.
func (o *Outbox) Run(ctx context.Context, c Channel, received int64) error {
	o.mu.Lock()
	o.running = true
	o.line.ack(received)
	again := append([]*entry(nil), o.line.sent...)
	o.mu.Unlock()
	defer func() {
		o.mu.Lock()
		defer o.mu.Unlock()
		o.running = false
		o.move()
	}()
	for _, e := range again {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := o.write(c, e); err != nil {
			return err
		}
	}
	timer := time.NewTimer(0)
	defer timer.Stop()
	for ctx.Err() == nil {
		o.mu.Lock()
		if o.closed {
			o.mu.Unlock()
			return errEnded
		}
		e, wait := o.line.next(time.Now())
		if e != nil {
			o.writing = e.size
		}
		o.mu.Unlock()
		if e != nil {
			if err := o.write(c, e); err != nil {
				return err
			}
			continue
		}
		var due <-chan time.Time
		if wait > 0 {
			timer.Reset(wait)
			due = timer.C
		}
		select {
		case <-o.ready:
		case <-due:
		case <-ctx.Done():
		}
	}
	return ctx.Err()
}

func (o *Outbox) write(c Channel, e *entry) error {
	began := time.Now()
	var err error
	if e.text != nil {
		err = c.SendText(e.text, channel.Normal)
	} else {
		err = c.SendBytes(e.stream, e.data)
	}
	o.mu.Lock()
	o.writing = 0
	first := !e.written && err == nil
	e.written = e.written || first
	if first && !o.options.Acks {
		if e.text == nil {
			o.line.streamed -= e.size
		}
		o.move()
	}
	o.mu.Unlock()
	if first && e.trace.Name != "" && o.options.Written != nil {
		o.options.Written(Timing{e.trace, e.queued, began, time.Now(), e.ahead, e.size, e.merged})
	}
	return err
}

// Flush returns once the device has everything sent so far, or can get no more as it is not connected.
func (o *Outbox) Flush(ctx context.Context) error {
	return o.wait(ctx, func() bool {
		return !o.running || len(o.line.waiting)+len(o.line.sent)+o.writing == 0
	})
}

// Close ends the outbox: nothing more is sent, and what waited goes.
func (o *Outbox) Close() {
	o.mu.Lock()
	o.closed = true
	o.line = newLine(o.options.Acks, o.line.limits)
	o.move()
	o.mu.Unlock()
	o.wake()
}

// wait returns once `done`, which is asked under the lock, or with an error once the session or ctx
// ended.
func (o *Outbox) wait(ctx context.Context, done func() bool) error {
	for {
		o.mu.Lock()
		if o.closed {
			o.mu.Unlock()
			return errEnded
		}
		if done() {
			o.mu.Unlock()
			return ctx.Err()
		}
		if o.moved == nil {
			o.moved = make(chan struct{})
		}
		moved := o.moved
		o.mu.Unlock()
		select {
		case <-moved:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// move lets those look again who wait; the lock is held.
func (o *Outbox) move() {
	if o.moved != nil {
		close(o.moved)
		o.moved = nil
	}
}
