package server

import (
	"fmt"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/port"
)

const artifact = "art_01J9Z3K4V5W6X7Y8Z9A0B1C2D3"

// answers has the agent host answer each method with this, and an error with a code that begins with "!".
func (h *host) answers(results map[string]string) {
	h.answer = func(p *port.Port, m message) {
		result := results[m.method]
		if code, failed := strings.CutPrefix(result, "!"); failed {
			p.Send(js.Value(fmt.Sprintf(`{"type":"error","id":%d,"error":{"code":%q,"message":"no"}}`, m.id, code)))
			return
		}
		p.Send(js.Value(fmt.Sprintf(`{"type":"response","id":%d,"result":%s}`, m.id, result)))
	}
}

// ask has the device make a request, and is its answer without the id.
func (d *device) ask(id int, method, params string) string {
	d.say(fmt.Sprintf(`{"type":"request","id":%d,"method":%q,"params":%s}`, id, method, params))
	synctest.Wait()
	for _, message := range d.messages() {
		m := read(js.Value(message))
		if m.isAnswer() && m.id == int64(id) {
			if m.kind == "error" {
				return string(m.text.Fields("error")[0])
			}
			return string(m.result)
		}
	}
	return ""
}

func TestFramesAreOfTheirSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := start(t)
		h.answers(map[string]string{"artifacts.content": `{}`, "artifacts.runtime": `"ran"`,
			"artifacts.served": `{"type":"text/html","text":"<p>","loose":true}`})
		phone, other := h.dial(h.key, nil, hello(4, "")), h.dial(h.key, nil, hello(4, ""))
		synctest.Wait()
		if got := phone.ask(1, "artifacts.openFrame", `{"id":"art_1"}`); !strings.Contains(got, "invalid_params") {
			t.Errorf("opens what is no artifact: %s", got)
		}
		opened := phone.ask(2, "artifacts.openFrame", `{"id":"`+artifact+`"}`)
		path, _ := js.Value(opened).Fields("path")[0].String()
		token := strings.Trim(strings.TrimPrefix(path, FramePath), "/")
		if len(token) != 43 {
			t.Fatalf("opens %s", opened)
		}
		params := func(message string) string {
			return fmt.Sprintf(`{"path":%q,"message":%s,"stream":"s"}`, path, message)
		}
		call := params(`{"v":1,"id":"a","kind":"call","cap":"files","op":"read"}`)
		if got := phone.ask(3, "artifacts.frameRuntime", call); got != `"ran"` {
			t.Errorf("answers %s", got)
		}
		want := `{"type":"request","id":3,"method":"artifacts.runtime","params":{"artifactId":"` + artifact +
			`","message":{"v":1,"id":"a","kind":"call","cap":"files","op":"read"},"stream":"s"}}`
		if got := h.asked[len(h.asked)-1]; got != want {
			t.Errorf("asks %s", got)
		}
		if got := other.ask(1, "artifacts.frameRuntime", call); !strings.Contains(got, "not_found") {
			t.Errorf("another session has the frame: %s", got)
		}
		other.ask(2, "artifacts.closeFrame", `{"path":"`+path+`"}`)

		// Once a page of it may load from elsewhere, it is offered nothing beyond the artifact.
		file, err := h.FrameFile(t.Context(), token, "/?page=0.1", "en")
		if err != nil || file == nil || file.Text != "<p>" {
			t.Fatalf("serves %+v, %v", file, err)
		}
		if got := phone.ask(4, "artifacts.frameRuntime", call); got != `{"v":1,"id":"a","ok":false,"error":{"code":"not_allowed","message":"remote.reopenArtifact"}}` {
			t.Errorf("answers %s", got)
		}
		if got := phone.ask(5, "artifacts.frameRuntime", params(`{"v":0,"id":"?","kind":"use","cap":"sample"}`)); got != `{"v":1,"id":"","ok":true,"value":null}` {
			t.Errorf("answers %s", got)
		}
		if got := phone.ask(6, "artifacts.frameRuntime", params(`{"v":1,"id":"b","kind":"call","cap":"db","op":"get"}`)); got != `"ran"` {
			t.Errorf("answers %s", got)
		}

		h.answers(map[string]string{"artifacts.content": "!not_found", "artifacts.served": "null"})
		if got := phone.ask(7, "artifacts.openFrame", `{"id":"`+artifact+`"}`); got != `{"code":"not_found","message":"no"}` {
			t.Errorf("answers %s", got)
		}
		if file, err := h.FrameFile(t.Context(), token, "/none", "en"); file != nil || err != nil {
			t.Errorf("serves %+v, %v", file, err)
		}
		if got := phone.ask(8, "artifacts.served", `{}`); !strings.Contains(got, "forbidden") {
			t.Errorf("answers %s", got)
		}
		if got := phone.ask(9, "artifacts.closeFrame", `{"path":"`+path+`"}`); got != "null" || h.frames.find(token) != nil {
			t.Errorf("answers %s", got)
		}
	})
}

func TestFramesEndWithTheirSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := start(t)
		h.answers(map[string]string{"artifacts.content": `{}`})
		phone := h.dial(h.key, nil, hello(4, ""))
		synctest.Wait()
		first := ""
		for i := range mostFrames + 1 {
			path, _ := js.Value(phone.ask(i, "artifacts.openFrame", `{"id":"`+artifact+`"}`)).Fields("path")[0].String()
			if i == 0 {
				first = strings.Trim(strings.TrimPrefix(path, FramePath), "/")
			}
		}
		if len(h.frames.all) != mostFrames || h.frames.find(first) != nil {
			t.Errorf("keeps %d frames", len(h.frames.all))
		}
		// One that is asked for as the session ends stays away too.
		h.answer = func(p *port.Port, m message) {}
		phone.say(`{"type":"request","id":100,"method":"artifacts.openFrame","params":{"id":"` + artifact + `"}}`)
		synctest.Wait()
		h.DisconnectDevice(h.id)
		if synctest.Wait(); len(h.frames.all) != 0 {
			t.Errorf("%d frames outlive their session", len(h.frames.all))
		}
	})
}
