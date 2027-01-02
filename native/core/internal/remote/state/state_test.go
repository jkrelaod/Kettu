package state

import (
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kettuai/kettu/native/core/internal/js"
)

func TestFile(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		name := filepath.Join(t.TempDir(), "remote", "some.json")
		logged, n := []string{}, 1
		open := func(read func(js.Object) string) *File {
			f, err := Open(name, func(level, text string) { logged = append(logged, level) },
				func() any { return map[string]any{"version": 1, "n": n} }, read)
			if err != nil {
				t.Fatal(err)
			}
			return f
		}
		content := func() string { text, _ := os.ReadFile(name); return string(text) }
		f := open(nil)
		f.Changed()
		time.Sleep(400 * time.Millisecond)
		n = 2
		f.Changed()
		synctest.Wait()
		if content() != "" {
			t.Error("writes each change on its own")
		}
		time.Sleep(100 * time.Millisecond)
		synctest.Wait()
		if !strings.Contains(content(), "  \"n\": 2") {
			t.Errorf("holds %q", content())
		}
		got := int64(0)
		open(func(fields js.Object) string { got, _ = fields["n"].SafeInteger(); return "" })
		if got != 2 || len(logged) > 0 {
			t.Errorf("reads %d, and says %q", got, logged)
		}

		// Of a newer version it keeps its hands off.
		os.WriteFile(name, []byte(`{"version":2}`), 0o666)
		f = open(nil)
		f.Changed()
		if err := f.Flush(); err != nil || content() != `{"version":2}` {
			t.Errorf("leaves %q (%v)", content(), err)
		}

		for _, broken := range []string{`{`, `[]`, `{"version":"1"}`, `{"version":1}`} {
			os.WriteFile(name, []byte(broken), 0o666)
			open(func(js.Object) string { return "no good" })
			if content() != "" {
				t.Errorf("keeps %q", broken)
			}
			time.Sleep(time.Millisecond)
		}
		if aside, _ := filepath.Glob(name + ".corrupt-*Z.json"); len(aside) != 4 {
			t.Errorf("sets aside %q", aside)
		}

		// A write that fails is tried again.
		folder := filepath.Dir(name)
		os.RemoveAll(folder)
		os.WriteFile(folder, nil, 0o666)
		var failures atomic.Int64
		f = &File{Wait: writeAfter, name: name, log: func(string, string) { failures.Add(1) }, data: func() any { return n }}
		f.Changed()
		if f.Flush() == nil || failures.Load() != 1 {
			t.Errorf("says %d failures", failures.Load())
		}
		time.Sleep(5 * time.Second)
		synctest.Wait()
		os.Remove(folder)
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if content() != "2\n" || failures.Load() != 2 {
			t.Errorf("holds %q after %d failures", content(), failures.Load())
		}
	})
}
