package port

import (
	"encoding/base64"
	"io"
	"net"
	"strings"
	"testing"

	"github.com/kettuai/kettu/native/core/internal/js"
)

// written is what the other side, which is not written in Go, makes of these messages.
var written = []struct{ text, filled, bytes string }{
	{`{"text":"é"}`, `{"text":"é"}`, "\x00\x00\x00\x0d" + `{"text":"é"}`},
	{
		`{"type":"response","id":1,"result":{"png":null,"list":[1,null]}}`,
		`{"type":"response","id":1,"result":{"png":"cGljdHVyZQ==","list":[1,""]}}`,
		"\x80\x00\x00\x7c\x00\x00\x00\x69" + `[{"type":"response","id":1,"result":{"png":null,"list":[1,null]}},[["result","png"],["result","list",1]]]` +
			"\x00\x00\x00\x07picture\x00\x00\x00\x00",
	},
	{`null`, `"YWxs"`, "\x80\x00\x00\x16\x00\x00\x00\x0b" + `[null,[[]]]` + "\x00\x00\x00\x03all"},
}

func TestMessages(t *testing.T) {
	near, far := net.Pipe()
	p := New(near)
	defer p.Close()
	go func() {
		for _, w := range written {
			io.WriteString(far, w.bytes)
		}
	}()
	for _, w := range written {
		m, err := p.Read()
		if err != nil || string(m.Text) != w.text {
			t.Fatalf("read %s, %v", m.Text, err)
		}
		filled := m.Filled(func(part Part) js.Value {
			return js.Value(js.Stringify(base64.StdEncoding.EncodeToString(part.Data)))
		})
		if string(filled) != w.filled {
			t.Errorf("filled it is %s", filled)
		}
		go func() {
			var files []File
			for _, part := range m.Parts {
				files = append(files, File{part.At, int64(len(part.Data)), strings.NewReader(string(part.Data))})
			}
			if files == nil {
				p.Send(m.Text)
			} else {
				p.SendFiles(m.Text, files)
			}
		}()
		sent := make([]byte, len(w.bytes))
		if io.ReadFull(far, sent); string(sent) != w.bytes {
			t.Errorf("sent %q, not %q", sent, w.bytes)
		}
	}
}

func TestBroken(t *testing.T) {
	part := func(json, rest string) string {
		return "\x80\x00\x00" + string(rune(4+len(json)+len(rest))) + "\x00\x00\x00" + string(rune(len(json))) + json + rest
	}
	for what, bytes := range map[string]string{
		"too long":               "\x10\x00\x00\x01",
		"without paths":          part(`[null]`, ""),
		"a path to nothing":      part(`[{},[["a"]]]`, "\x00\x00\x00\x00"),
		"a path to a value":      part(`[{"a":1},[["a"]]]`, "\x00\x00\x00\x00"),
		"no value":               part(`[{"a":null},[["a"]]]`, ""),
		"a value past the end":   part(`[{"a":null},[["a"]]]`, "\x00\x00\x00\x02a"),
		"more than the values":   part(`[{"a":null},[["a"]]]`, "\x00\x00\x00\x00a"),
		"more JSON than message": "\x80\x00\x00\x05\x00\x00\x00\x02[]",
	} {
		near, far := net.Pipe()
		go func() {
			io.WriteString(far, bytes)
			far.Close()
		}()
		if m, err := New(near).Read(); err == nil {
			t.Errorf("%s: read %s", what, m.Text)
		}
		near.Close()
	}
}

func TestShortFile(t *testing.T) {
	near, far := net.Pipe()
	go io.Copy(io.Discard, far)
	p := New(near)
	if err := p.SendFiles(js.Value(`null`), []File{{Size: 9, Data: strings.NewReader("short")}}); err == nil {
		t.Error("a file that ended early was sent")
	}
	if err := p.Send(js.Value(`1`)); err == nil {
		t.Error("the port goes on after half a message")
	}
}
