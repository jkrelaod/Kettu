package devices

import (
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func quiet(t *testing.T) func(level, text string) {
	return func(level, text string) { t.Logf("%s: %s", level, text) }
}

func open(t *testing.T, folder string) *Store {
	t.Helper()
	s, err := Open(folder, quiet(t))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// device is one whose key is 32 times the same byte.
func device(fill byte) Device {
	key := []byte(strings.Repeat(string([]byte{fill}), 32))
	return Device{PublicKey: base64.StdEncoding.EncodeToString(key), Name: fmt.Sprint("Phone ", fill), Kind: "ios", Platform: "iOS 26.1"}
}

func TestKeepsDevices(t *testing.T) {
	folder := t.TempDir()
	s := open(t, folder)
	account := "account"
	one := device(1)
	one.Account = &account
	added, ok := s.Add(one, nil)
	if !ok || added.ID != "72cd6e8422c407fb6d098690f1130b7d" || added.AddedAt == 0 {
		t.Fatalf("adds %+v", added)
	}
	if _, ok := s.Add(device(2), func() bool { return false }); ok || len(s.List()) != 1 {
		t.Error("keeps a device that was not allowed")
	}
	two, _ := s.Add(device(2), func() bool { return true })
	s.SetPush(added.ID, []byte(`{"target":null}`))
	s.Connected(added.ID)
	if !s.Said(added.ID, nil, "iOS 27") || s.Said(added.ID, nil, "iOS 27") || !s.Rename(added.ID, "Mine") || s.Rename(added.ID, " ") {
		t.Error("does not note what changed")
	}
	if !s.Remove(two.ID) || s.Remove(two.ID) {
		t.Error("does not remove once")
	}

	s = open(t, folder)
	got, ok := s.WithKey(one.Key())
	if !ok || got.Name != "Mine" || got.Platform != "iOS 27" || got.Account != nil || got.LastConnectedAt == nil || !s.Push(got.ID).Fields("target")[0].Exists() {
		t.Errorf("reads %+v", got)
	}
	if _, ok := s.WithKey(two.Key()); ok || !s.WasRemoved(two.Key()) || s.WasRemoved(one.Key()) {
		t.Error("does not tell a removed device")
	}
	// Paired again, a device starts over.
	s.Add(one, nil)
	s.Add(device(2), nil)
	if s.Push(got.ID) != nil || s.WasRemoved(two.Key()) || len(s.List()) != 2 {
		t.Error("does not start over")
	}
}

func TestReadsOnlyDevicesItCanTrust(t *testing.T) {
	folder := t.TempDir()
	file := filepath.Join(folder, "devices.json")
	entry := func(fill byte, id, rest string) string {
		if id == "" {
			id = ID([]byte(strings.Repeat(string([]byte{fill}), 32)))
		}
		return fmt.Sprintf(`{"id":"%s","publicKey":"%s","name":"Phone","kind":"ios","platform":"iOS","addedAt":1%s}`, id, device(fill).PublicKey, rest)
	}
	write := func(devices ...string) {
		os.WriteFile(file, []byte(`{"version":1,"devices":[`+strings.Join(devices, ",")+`]}`), 0o666)
	}
	// As an older version wrote it, and one whose id is another key's.
	write(entry(1, "", `,"lastConnectedAt":null`), entry(2, ID(make([]byte, 32)), `,"lastConnectedAt":5`))
	s := open(t, folder)
	if list := s.List(); len(list) != 1 || list[0].PublicKey != device(1).PublicKey {
		t.Errorf("reads %+v", list)
	}
	for _, broken := range []string{
		entry(1, "", ``), entry(1, "", `,"lastConnectedAt":-1`), entry(1, "", `,"lastConnectedAt":null,"account":""`),
		strings.Replace(entry(1, "", `,"lastConnectedAt":null`), "Phone", " Phone", 1),
		strings.Replace(entry(1, "", `,"lastConnectedAt":null`), `"publicKey":"A`, `"publicKey":"B A`, 1),
	} {
		write(broken)
		if list := open(t, folder).List(); len(list) != 0 {
			t.Errorf("reads %s", broken)
		}
		if _, err := os.Stat(file); err == nil {
			t.Errorf("leaves %s", broken)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestActivity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		folder, id := t.TempDir(), strings.Repeat("a", 32)
		open := func() *Activity {
			a, err := OpenActivity(folder, quiet(t))
			if err != nil {
				t.Fatal(err)
			}
			return a
		}
		a := open()
		want := func(want string) {
			t.Helper()
			got := []string{}
			for _, e := range a.List(id) {
				got = append(got, strings.TrimSpace(fmt.Sprint(e.Kind, " ", e.ProjectPath, e.SessionID, " ", string(e.Title))))
			}
			if text := strings.Join(got, ", "); text != want {
				t.Errorf("lists %s, not %s", text, want)
			}
		}
		title := strings.Repeat("é", 300)
		a.Opened(id)
		a.Opened(id)
		a.OpenedTerminal(id, "1", "/p")
		a.NoteSession(id, SessionCreated, "s", nil)
		a.NoteSession(id, SessionDeleted, "s", &title)
		a.LeftTerminal(id, "1", "/p")
		a.Ended(id)
		a.Ended(id)
		time.Sleep(9 * time.Minute)
		// Back soon, all is as it was.
		a.Opened(id)
		a.OpenedTerminal(id, "1", "/p")
		all := `session-deleted s "` + strings.Repeat("é", 200) + `", session-created s null, terminal-opened /p, connected`
		want(all)
		a.LeftTerminal(id, "1", "/p")
		a.Ended(id)
		time.Sleep(11 * time.Minute)
		a.Opened(id)
		want("connected, terminal-closed /p, " + all)
		a.Flush()
		a = open()
		want("connected, terminal-closed /p, " + all)
		time.Sleep(30*24*time.Hour - 5*time.Minute)
		want("connected")
		for range 600 {
			a.Note(id, Event{Kind: Paired})
		}
		if n := len(a.List(id)); n != 500 {
			t.Errorf("keeps %d events", n)
		}
	})
}
