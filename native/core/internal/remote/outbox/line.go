package outbox

import (
	"slices"
	"time"

	"github.com/kettuai/kettu/native/core/internal/js"
)

// limits are how much may be on its way to a device, and wait for it.
type limits struct {
	// inFlight messages and inFlightBytes may be written and not acknowledged before the next ones
	// wait. reserve bytes more are for messages that are high, so that they pass a file.
	inFlight, inFlightBytes, reserve int
	// small is how long an answer or a batch of patches is at most that counts as high.
	small int
	// Past queued messages or queuedBytes that wait, the patches among them are dropped.
	queued, queuedBytes int
	// Past kept messages, or keptBytes that still wait, the device cannot keep up at all.
	kept, keptBytes int
	// mergedBytes is how long a batch of patches grows at most.
	mergedBytes int
}

var usual = limits{
	inFlight:      256,
	inFlightBytes: 4 << 20,
	reserve:       64 << 10,
	small:         16 << 10,
	queued:        1024,
	queuedBytes:   8 << 20,
	kept:          4096,
	keptBytes:     32 << 20,
	mergedBytes:   256 << 10,
}

const (
	// bulkOver is how long a text is at least that counts as bulk.
	bulkOver = 64 << 10
	// maxPace is the longest time a device may let patches wait.
	maxPace = 10 * time.Second
)

// line holds what waits for a device and what the device has not acknowledged, and says what goes
// next. With acks it is told what the device has; without, a message is gone once it is written.
type line struct {
	limits
	acks bool

	// waiting is not written yet, and sent is written and not acknowledged, each oldest first.
	waiting, sent []*entry
	// others counts the messages waiting that are no patches, whose turn ends a wait for the pace.
	others int

	waitingBytes, sentBytes, sentHigh int
	// streamed counts the bytes of streams that wait or are not acknowledged.
	streamed int

	written, acked int64

	pace        time.Duration
	lastPatches time.Time

	// dropAt and dropBytesAt are where the next look for patches to drop is due.
	dropAt, dropBytesAt int
	// reading holds the streams that answer a request to show a session.
	reading map[uint32]bool
}

func newLine(acks bool, limits limits) *line {
	l := &line{limits: limits, acks: acks, reading: map[uint32]bool{}}
	l.dropAt, l.dropBytesAt = min(l.queued, l.kept), min(l.queuedBytes, l.keptBytes)
	return l
}

// add puts a message into the line. It tells how many messages it dropped for a device that fell
// behind, and whether even what is left is too much.
func (l *line) add(e *entry) (dropped int, behind bool) {
	if e.answer && e.stream != 0 && isReading(e.trace.Name) {
		l.reading[e.stream] = true
	}
	l.rank(e)
	if e.stream != 0 && !e.answer && e.text != nil {
		delete(l.reading, e.stream) // The stream's last message.
	}
	e.merged = 1
	if !l.acks {
		l.push(e)
		return 0, l.tooMuch()
	}
	// A merged batch adds its bytes too, so the limits are looked at either way.
	if e.batch == nil || !l.merge(e) {
		if e.key != "" {
			l.replace(e)
		}
		l.push(e)
	}
	if len(l.waiting) > l.dropAt || l.waitingBytes > l.dropBytesAt || l.tooMuch() {
		dropped = l.drop()
	}
	return dropped, l.tooMuch()
}

// tooMuch tells whether the device cannot keep up. One long message alone may always go.
func (l *line) tooMuch() bool {
	if len(l.waiting)+len(l.sent) > l.kept {
		return true
	}
	if l.waitingBytes <= l.keptBytes {
		return false
	}
	messages := 0
	for _, e := range l.waiting {
		if !e.resync {
			messages++
		}
	}
	return messages > 1
}

// rank gives a message its priority.
func (l *line) rank(e *entry) {
	switch {
	case e.stream != 0 && !e.answer:
		e.priority = bulk
		if l.reading[e.stream] {
			e.priority = normal
		}
	case e.urgent, (e.answer || e.batch != nil) && e.size <= l.small:
		e.priority = high
	case e.size > bulkOver && !(e.answer && isReading(e.trace.Name)):
		e.priority = bulk
	default:
		e.priority = normal
	}
}

func (l *line) push(e *entry) {
	l.waiting = append(l.waiting, e)
	l.waitingBytes += e.size
	if e.batch == nil {
		l.others++
	}
	if e.text == nil {
		l.streamed += e.size
	}
}

func (l *line) take(at int) *entry {
	e := l.waiting[at]
	l.waiting = slices.Delete(l.waiting, at, at+1)
	l.waitingBytes -= e.size
	if e.batch == nil {
		l.others--
	}
	return e
}

// replace takes out the message before this one that says the same state. The new one goes last, so
// that it stays behind the answers and patches it follows, and none is looked for before a resync.
func (l *line) replace(e *entry) {
	for i := len(l.waiting) - 1; i >= 0 && !l.waiting[i].resync; i-- {
		if l.waiting[i].key == e.key {
			e.merged += l.take(i).merged
			return
		}
	}
}

// merge adds a batch to the one of its session that it follows, when only patches wait behind that
// one, so that nothing else changes places with it.
func (l *line) merge(e *entry) bool {
	for i := len(l.waiting) - 1; i >= 0 && l.waiting[i].batch != nil; i-- {
		into := l.waiting[i]
		if into.batch.session != e.batch.session {
			continue
		}
		if !e.batch.follows(into.batch) || into.size+e.size > l.mergedBytes {
			return false
		}
		into.batch.seq = e.batch.seq
		into.batch.patches = append(into.batch.patches, e.batch.patches...)
		into.size += e.size
		into.merged++
		l.waitingBytes += e.size
		l.rank(into)
		return true
	}
	return false
}

// drop lets go of the patches, and of each state but the newest, and has the device fetch its
// sessions again.
func (l *line) drop() int {
	newest := map[string]*entry{}
	for _, e := range l.waiting {
		if e.key != "" {
			newest[e.key] = e
		}
	}
	before, patches, resync := len(l.waiting), false, false
	l.waiting = slices.DeleteFunc(l.waiting, func(e *entry) bool {
		patches = patches || e.batch != nil
		resync = resync || e.resync
		return e.batch != nil || e.key != "" && newest[e.key] != e
	})
	dropped := before - len(l.waiting)
	if patches && !resync {
		text := js.Value(`{"type":"resync"}`)
		l.waiting = append(l.waiting, &entry{text: text, size: len(text), resync: true, merged: 1})
	}
	l.others, l.waitingBytes = len(l.waiting), 0
	for _, e := range l.waiting {
		l.waitingBytes += e.size
	}
	// What is left stays until the device reads it, so the next look waits for twice as much.
	l.dropAt = min(l.kept, max(l.queued, len(l.waiting)*2))
	l.dropBytesAt = min(l.keptBytes, max(l.queuedBytes, l.waitingBytes*2))
	return dropped
}

// next takes out the message whose turn it is and numbers it. Without one it tells how long patches
// have to wait for the pace, or 0 when there is nothing to write before the line changes.
func (l *line) next(now time.Time) (e *entry, wait time.Duration) {
	if len(l.waiting) <= l.queued {
		l.dropAt = min(l.queued, l.kept)
	}
	if l.waitingBytes <= l.queuedBytes {
		l.dropBytesAt = min(l.queuedBytes, l.keptBytes)
	}
	if len(l.waiting) == 0 || len(l.sent) >= l.inFlight {
		return nil, 0
	}
	if !l.acks {
		e = l.take(0)
		if e.text == nil {
			l.streamed -= e.size
		}
		return e, 0
	}
	if l.others == 0 {
		wait = max(0, l.lastPatches.Add(l.pace).Sub(now))
	}
	at := l.pick(wait > 0)
	if at < 0 {
		return nil, wait
	}
	passed := slices.ContainsFunc(l.waiting[:at], func(e *entry) bool { return e.revision })
	e = l.take(at)
	switch {
	case e.batch != nil:
		l.lastPatches = now
		if e.batch.from != e.batch.seq {
			e.text = e.batch.text()
		}
	case passed && e.revision:
		// Sent ahead of earlier changes, it must not say that the device has the list up to here:
		// should the connection end before those arrive, the device would ask only for later ones.
		event := e.text.Fields("event")[0]
		e.text = e.text.With("event", event.With("rev", nil))
	}
	e.batch = nil
	l.written++
	e.seq = l.written
	l.sent = append(l.sent, e)
	l.sentBytes += e.size
	if e.priority == high {
		l.sentHigh += e.size
	}
	return e, 0
}

// pick is where the message lies whose turn it is, or -1. First come the high ones and then the
// normal ones that may pass those before them, and at last the oldest.
func (l *line) pick(paced bool) int {
	for _, priority := range []priority{high, normal} {
		for i, e := range l.waiting {
			if e.priority == priority && !(paced && e.batch != nil) && l.fits(e) && l.mayPass(i, e) {
				return i
			}
		}
	}
	if e := l.waiting[0]; !(paced && e.batch != nil) && l.fits(e) {
		return 0
	}
	return -1
}

// fits tells whether a message may be on its way with those that are. One may always.
func (l *line) fits(e *entry) bool {
	return len(l.sent) == 0 || l.sentBytes+e.size <= l.inFlightBytes ||
		e.priority == high && l.sentHigh+e.size <= l.reserve
}

// mayPass tells whether a message may go before all those ahead of it in the line.
func (l *line) mayPass(at int, e *entry) bool {
	for _, earlier := range l.waiting[:at] {
		switch {
		case e.priority == normal && earlier.priority != bulk,
			e.stream != 0 && earlier.stream == e.stream,
			e.key != "" && earlier.key == e.key,
			e.resync && earlier.priority == high:
			return false
		// Patches stay behind a resync, and like answers behind whatever is about their session.
		case e.batch != nil && earlier.resync,
			(e.batch != nil || e.answer) && e.session != "" && earlier.session == e.session:
			return false
		// The output before the answer that attaches a terminal is in that answer too, which a device
		// tells by the order alone.
		case e.answerFor != "" && earlier.outputOf != "" &&
			(e.answerFor == anyTerminal || e.answerFor == earlier.outputOf):
			return false
		}
	}
	return true
}

// resumes tells whether a device that has the first `received` messages can go on from there: it
// acknowledged no fewer before, and cannot have more than were written.
func (l *line) resumes(received int64) bool {
	return l.acks && received >= l.acked && received <= l.written
}

// ack forgets what the device has, and tells whether that is more than it said before.
func (l *line) ack(received int64) bool {
	if !l.acks || received <= l.acked || received > l.written {
		return false
	}
	l.acked = received
	done := 0
	for _, e := range l.sent {
		if e.seq > received {
			break
		}
		done++
		l.sentBytes -= e.size
		if e.priority == high {
			l.sentHigh -= e.size
		}
		if e.text == nil {
			l.streamed -= e.size
		}
	}
	l.sent = slices.Delete(l.sent, 0, done)
	return true
}
