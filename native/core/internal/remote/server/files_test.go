package server

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/port"
)

// request asks the host for something, and gives its answer.
func (d *device) request(t *testing.T, id int, method string, params any) js.Value {
	t.Helper()
	d.say(js.Stringify(map[string]any{"type": "request", "id": id, "method": method, "params": params}))
	var answer js.Value
	until(t, "the answer to "+method, func() bool {
		for _, text := range d.messages() {
			if got, _ := js.Value(text).Fields("id")[0].SafeInteger(); got == int64(id) {
				answer = js.Value(text)
				return true
			}
		}
		return false
	})
	return answer
}

// download is what came on the stream of an answer, once that has ended.
func (d *device) download(t *testing.T, answer js.Value) string {
	t.Helper()
	stream, _ := answer.At("result", "bytes", "$stream").SafeInteger()
	until(t, "the end of the stream", func() bool {
		for _, text := range d.messages() {
			fields := js.Value(text).Fields("type", "stream")
			kind, _ := fields[0].String()
			if of, _ := fields[1].SafeInteger(); of == stream && kind == "stream.end" {
				return true
			}
		}
		return false
	})
	d.mu.Lock()
	defer d.mu.Unlock()
	return string(d.bytes[uint32(stream)])
}

func code(answer js.Value) string {
	code, _ := answer.At("error", "code").String()
	return code
}

func (h *host) phone() *device {
	h.t.Helper()
	phone := h.dial(h.key, nil, hello(4, ""))
	until(h.t, "the welcome", phone.isWelcome)
	return phone
}

// file is the whole path of a new file a.txt.
func file(t *testing.T, text string) string {
	t.Helper()
	folder, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(folder, "a.txt")
	if err := os.WriteFile(path, []byte(text), 0o666); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestReadsFilesForADevice(t *testing.T) {
	h := start(t)
	phone := h.phone()
	path := file(t, "0123456789")
	folder := filepath.Dir(path)
	answer := phone.request(t, 1, "file.read", map[string]any{"path": "a.txt", "projectPath": folder, "offset": 2, "length": 5})
	if got := phone.download(t, answer); got != "23456" || !strings.Contains(string(answer), `"kind":"granted","name":"a.txt","size":10,`) {
		t.Errorf("gets %q with %s", got, answer)
	}
	for i, test := range []struct{ path, want string }{{".", "is_directory"}, {"none", "not_found"}, {"../a.txt", ""}} {
		answer := phone.request(t, 10+i, "file.read", map[string]any{"path": test.path, "projectPath": folder})
		if kind, _ := answer.At("result", "kind").String(); kind != test.want || kind == "" && code(answer) != "invalid_params" {
			t.Errorf("%s gives %s", test.path, answer)
		}
	}
	for i, part := range []map[string]any{{"offset": 11}, {"offset": -1}, {"length": "5"}} {
		part["path"] = path
		if answer := phone.request(t, 20+i, "file.read", part); code(answer) != "invalid_params" {
			t.Errorf("%v gives %s", part, answer)
		}
	}
	answer = phone.request(t, 30, "file.archive", map[string]any{"paths": []string{"a.txt"}, "projectPath": folder})
	if got := phone.download(t, answer); !strings.HasPrefix(got, "PK\x03\x04") || !strings.Contains(got, "0123456789") || !strings.Contains(string(answer), `"archiveName":"a.txt.zip","entryCount":1`) {
		t.Errorf("gets %d bytes with %s", len(got), answer)
	}
	if answer = phone.request(t, 31, "file.archive", map[string]any{"paths": []string{"none"}, "projectPath": folder}); !strings.Contains(string(answer), `"result":{"kind":"not_found"}`) {
		t.Errorf("says %s", answer)
	}
	if len(h.asked) != 0 {
		t.Errorf("the agent host was asked %q", h.asked)
	}
}

// The agent host says which file of a session a device may have. Nothing else may be read for that.
func TestReadsOnlyMediaThatIsGranted(t *testing.T) {
	h := start(t)
	path := file(t, "picture")
	result := ""
	h.answer = func(p *port.Port, m message) {
		p.Send(js.Value(fmt.Sprintf(`{"type":"response","id":%d,"result":%s}`, m.id, result)))
	}
	phone := h.phone()
	granted := `{"kind":"granted","file":{"path":` + js.Stringify(path) + `,"name":"a.txt","size":7,"mime":"image/png","version":"v1"}}`
	ask := map[string]any{"projectPath": "/p", "path": "shown.png", "sessionId": "s1", "more": 1}
	result = granted
	answer := phone.request(t, 1, "media.read", ask)
	if got := phone.download(t, answer); got != "picture" || strings.Contains(string(answer), filepath.Base(filepath.Dir(path))) ||
		!strings.Contains(string(answer), `"media":{"name":"a.txt","size":7,"mime":"image/png","version":"v1","mtimeMs":`) {
		t.Errorf("gets %q with %s", got, answer)
	}
	if want := `"method":"media.authorize","params":{"projectPath":"/p","path":"shown.png","sessionId":"s1"}}`; !strings.HasSuffix(h.asked[0], want) {
		t.Errorf("asks %s", h.asked[0])
	}
	result = `{"kind":"forbidden","file":{"path":` + js.Stringify(path) + `}}`
	if answer = phone.request(t, 2, "media.read", ask); !strings.Contains(string(answer), `"result":{"kind":"forbidden"}`) {
		t.Errorf("says %s", answer)
	}
	// Somebody who can write in the folder puts a link there once the host has agreed.
	result = granted
	secret := file(t, "secrets")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, path); err != nil && runtime.GOOS == "windows" {
		t.Skip("this computer makes no links")
	}
	if answer = phone.request(t, 3, "media.read", ask); !strings.Contains(string(answer), `"result":{"kind":"not_found"}`) {
		t.Errorf("says %s", answer)
	}
}

func TestReadsSomeFilesAtOnce(t *testing.T) {
	h := start(t)
	h.Texts.Set(nil, map[string]string{"remote.mediaBusy": "Too many at once"})
	wait := make(chan struct{})
	h.answer = func(p *port.Port, m message) {
		go func() {
			<-wait
			p.Send(js.Value(fmt.Sprintf(`{"type":"response","id":%d,"result":{"kind":"not_media"}}`, m.id)))
		}()
	}
	phone := h.phone()
	for i := range mostStreams {
		phone.say(fmt.Sprintf(`{"type":"request","id":%d,"method":"media.read","params":{}}`, i+1))
	}
	until(t, "the questions", func() bool { h.mu.Lock(); defer h.mu.Unlock(); return len(h.asked) == mostStreams })
	if answer := phone.request(t, 100, "media.read", nil); !strings.Contains(string(answer), `"code":"busy","message":"Too many at once"`) {
		t.Errorf("says %s", answer)
	}
	// Files that no session shows have places of their own.
	if answer := phone.request(t, 101, "file.read", map[string]any{"path": "/none"}); code(answer) != "" {
		t.Errorf("says %s", answer)
	}
	close(wait)
	until(t, "the answers", func() bool { return len(phone.messages()) == mostStreams+2 })
	if answer := phone.request(t, 102, "media.read", nil); code(answer) != "" {
		t.Errorf("says %s", answer)
	}
}
