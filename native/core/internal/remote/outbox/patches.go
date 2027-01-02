package outbox

import (
	"bytes"
	"fmt"
	"unicode/utf8"

	"github.com/kettuai/kettu/native/core/internal/js"
)

// batch is what changed in one session, in one event or in several that follow each other.
type batch struct {
	session   string
	from, seq int64
	// epoch is the start of the host the numbers belong to, missing from older hosts.
	epoch js.Value
	// patches holds the array of each event.
	patches []js.Value
}

// batchOf reads the batch of an event, or nothing when later ones may not merge with it.
func batchOf(value js.Value) *batch {
	fields := value.Fields("sessionId", "seq", "from", "epoch", "patches")
	session, named := fields[0].String()
	seq, numbered := fields[1].SafeInteger()
	if !named || !numbered || fields[2].Exists() || !fields[4].IsArray() {
		return nil
	}
	b := &batch{session: session, from: seq, seq: seq, patches: fields[4:5:5]}
	if fields[3].IsString() {
		b.epoch = fields[3]
	}
	return b
}

// follows tells whether the batch goes on where the other one ends. The numbers of two starts of the
// host never compare.
func (b *batch) follows(other *batch) bool {
	if b.epoch.Exists() && other.epoch.Exists() {
		mine, _ := b.epoch.String()
		theirs, _ := other.epoch.String()
		if mine != theirs {
			return false
		}
	}
	return other.seq+1 == b.from
}

// text is the event that holds the whole batch and says the first number it covers.
func (b *batch) text() js.Value {
	size := 200
	for _, patches := range b.patches {
		size += len(patches)
	}
	out := make([]byte, 0, size)
	out = fmt.Appendf(out, `{"type":"event","event":{"type":"session.patches","batch":{"sessionId":%s,"seq":%d,"from":%d`,
		js.Stringify(b.session), b.seq, b.from)
	if b.epoch.Exists() {
		out = append(append(out, `,"epoch":`...), b.epoch...)
	}
	out = append(out, `,"patches":[`...)
	for i, patch := range merge(b.patches) {
		if i > 0 {
			out = append(out, ',')
		}
		out = patch.append(out)
	}
	return append(out, `]}}}`...)
}

// patch is one change, or several that come to one.
type patch struct {
	value js.Value
	op    string
	id    js.Value
	// texts are the strings that are added to an entry one after the other, when more than one.
	texts []js.Value
}

// outputLimit is how much of a tool's output a device shows, in UTF-16 units.
const outputLimit = 64 << 10

// merge brings patches that follow each other to as few as give the same thread.
func merge(batches []js.Value) []patch {
	var out []patch
	// open is where each entry's latest update lies that nothing has touched since.
	open := map[string]int{}
	for _, patches := range batches {
		for _, value := range patches.Array() {
			fields := value.Fields("op", "id", "text", "changes", "entry")
			op, _ := fields[0].String()
			id, _ := fields[1].String()
			next := patch{value: value, op: op, id: fields[1]}
			last := &patch{}
			if len(out) > 0 {
				last = &out[len(out)-1]
			}
			switch op {
			case "entry.appendText", "entry.appendOutput":
				delete(open, id)
				if last.op == op && bytes.Equal(last.id, next.id) && fields[2].IsString() {
					if last.texts == nil {
						last.texts = []js.Value{last.value.Fields("text")[0]}
					}
					last.texts = append(last.texts, fields[2])
					continue
				}
			case "entry.update":
				// An entry made active again clears what failed, even if it changes again at once.
				if status, _ := fields[3].Fields("status")[0].String(); status == "active" {
					delete(open, id)
				} else if at, ok := open[id]; ok {
					out[at].value = update(op, next.id, out[at].value, fields[3])
					continue
				} else {
					open[id] = len(out)
				}
			case "session.update":
				if last.op == op {
					last.value = update(op, nil, last.value, fields[3])
					continue
				}
			case "entry.add":
				id, _ := fields[4].Fields("id")[0].String()
				delete(open, id)
			default: // The thread begins anew, or loses its end.
				clear(open)
			}
			out = append(out, next)
		}
	}
	return out
}

// update is an update with more changes.
func update(op string, id, earlier, changes js.Value) js.Value {
	out := fmt.Appendf(nil, `{"op":"%s"`, op)
	if id.Exists() {
		out = append(append(out, `,"id":`...), id...)
	}
	out = append(append(out, `,"changes":`...), js.Spread(earlier.Fields("changes")[0], changes)...)
	return append(out, '}')
}

func (p *patch) append(out []byte) []byte {
	if p.texts == nil {
		return append(out, p.value...)
	}
	out = fmt.Appendf(out, `{"op":"%s","id":%s,"text":`, p.op, p.id)
	from := len(out)
	out = append(out, '"')
	for _, text := range p.texts {
		out = append(out, text[1:len(text)-1]...)
	}
	out = append(out, '"')
	// A device keeps only the end of an output, so more than it shows need not be sent.
	if p.op == "entry.appendOutput" && len(out)-from > 2*outputLimit {
		text, _ := js.Value(out[from:]).String()
		if js.Len(text) > 2*outputLimit {
			out = append(out[:from], js.Stringify(end(text, outputLimit+1))...)
		}
	}
	return append(out, '}')
}

// end is the last units of a text, and one more where a character would be cut in half.
func end(text string, units int) string {
	at := len(text)
	for units > 0 && at > 0 {
		r, size := utf8.DecodeLastRuneInString(text[:at])
		at -= size
		if units--; r > 0xffff {
			units--
		}
	}
	return text[at:]
}
