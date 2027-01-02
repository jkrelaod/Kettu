package transfer

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/channel"
	"github.com/kettuai/kettu/native/core/internal/remote/devices"
	"github.com/kettuai/kettu/native/core/internal/remote/lane"
)

func TestSendsAFile(t *testing.T) {
	b := start(t)
	text := long("0123456789", 30_000)
	b.write("proj/a.txt", text)
	for _, test := range []struct {
		offset, length any
		from, to       int
	}{
		{nil, nil, 0, len(text)},
		{100_000, nil, 100_000, len(text)},
		{5, 10, 5, 15},
		{len(text) - 5, 10, len(text) - 5, len(text)},
		{len(text), nil, len(text), len(text)},
		{0, 0, 0, 0},
		{-1, "10", 0, len(text)}, // What is no number of bytes counts as none.
	} {
		line, data, err := b.read(map[string]any{"op": "pull-file", "path": "a.txt", "projectPath": b.path("proj"),
			"offset": test.offset, "length": test.length})
		if err != nil || string(data) != text[test.from:test.to] {
			t.Errorf("from %v for %v there are %d bytes, with %v", test.offset, test.length, len(data), err)
		}
		says(t, line, fmt.Sprintf(`{"ok":true,"filename":"a.txt","sizeBytes":%d,"offset":%d,"length":%d,"mtimeMs":"*"}`,
			len(text), test.from, test.to-test.from))
	}
}

func TestFilesThatAreNotSent(t *testing.T) {
	b := start(t)
	b.write("proj/a.txt", "text")
	for path, want := range map[string]string{
		"../b":    "invalid_params: Invalid file path",
		"missing": "not_found: File not found",
		".":       "invalid_params: Target path is a directory",
	} {
		_, _, err := b.read(map[string]any{"op": "pull-file", "path": path, "projectPath": b.path("proj")})
		refuses(t, err, want)
	}
	_, _, err := b.read(map[string]any{"op": "pull-file", "path": "a.txt", "projectPath": b.path("proj"), "offset": 5})
	refuses(t, err, "invalid_params: offset exceeds file size")
	_, _, err = b.read(map[string]any{"path": "a.txt"})
	refuses(t, err, "invalid_params: file-transfer meta.op is required")
	_, _, err = b.read(map[string]any{"op": "delete"})
	refuses(t, err, "invalid_params: Unsupported file-transfer op: delete")
}

func TestSendsAnArchive(t *testing.T) {
	b := start(t)
	b.write("proj/src/a.txt", long("a", 4<<20)) // More than is sent before any of it is read.
	gone := b.write("proj/src/b.txt", "b")
	ask := map[string]any{"op": "pull-archive", "paths": []string{"src", "missing"}, "projectPath": b.path("proj"), "archiveName": "My files"}
	line, data, err := b.read(ask)
	b.must(err)
	says(t, line, `{"ok":true,"archiveName":"My files.zip","entryCount":2}`)
	if got := b.inside(strings.NewReader(string(data))); len(got) != 2 || got[1] != "src/b.txt: b" {
		t.Errorf("has %d files", len(got))
	}

	// One that goes meanwhile ends the stream with an error, and not as if it was whole.
	stream, err := b.open(b.lane, "file-transfer", ask)
	b.must(err)
	b.line(stream)
	b.must(os.Remove(gone))
	if _, err := io.ReadAll(stream); err == nil {
		t.Error("half an archive ends as a whole one")
	}

	ask["paths"] = []string{"missing"}
	_, _, err = b.read(ask)
	refuses(t, err, "not_found: No readable files found for archive")
	ask["paths"] = []any{5}
	_, _, err = b.read(ask)
	refuses(t, err, "invalid_params: Every path must be a string")
	ask["paths"] = strings.Split(long("a,", 200), ",")
	_, _, err = b.read(ask)
	refuses(t, err, "invalid_params: paths must be a non-empty array")
	ask["paths"] = []string{"src", "../other"}
	_, _, err = b.read(ask)
	refuses(t, err, "invalid_params: Invalid path: ../other")
}

// upload is what a device says of a file it sends.
func upload(name, data string, more ...any) map[string]any {
	meta := map[string]any{"op": "push-file", "filename": name, "sizeBytes": len(data), "sha256": sum(data)}
	for i := 0; i < len(more); i += 2 {
		meta[more[i].(string)] = more[i+1]
	}
	return meta
}

func TestSavesAnUpload(t *testing.T) {
	b := start(t)
	big := long("0123456789", 50_000)
	b.must(os.Mkdir(b.path("proj"), 0o777))
	project := b.path("proj")
	save := func(folder, as, data string, meta map[string]any) {
		t.Helper()
		lines := b.send("file-transfer", meta, data)
		says(t, lines[0], `{"ok":true,"resumeOffset":0}`)
		says(t, lines[1], js.Stringify(map[string]any{"done": true, "savedPath": b.path(folder, as), "savedName": as,
			"bytesWritten": len(data), "sha256": sum(data)}))
	}
	save("proj", "a.txt", "one", upload("a.txt", "one", "projectPath", project))
	save("proj", "a (1).txt", "two", upload("a.txt", "two", "projectPath", project, "overwrite", "rename"))
	save("proj", "a.txt", "three", upload("a.txt", "three", "projectPath", project, "overwrite", "replace"))
	b.has("proj", "a.txt: three", "a (1).txt: two")
	save(filepath.Join("proj", "new", "deep"), "b", big, upload("b", big, "projectPath", project, "targetDir", "new/deep"))
	save("whole", "c", "", upload("c", "", "targetDir", b.path("whole")))
	// Without any folder it is for the inbox.
	save("inbox", "d", "d", upload("d", "d", "sha256", nil))
	b.has("inbox", "d: d")
	if info, err := os.Stat(b.path("inbox", "d")); err != nil || info.Mode().Perm()&0o077 != 0 && filepath.Separator == '/' {
		t.Errorf("others may read it: %v, %v", info.Mode(), err)
	}
}

func TestUploadsThatAreNotSaved(t *testing.T) {
	b := start(t)
	b.write("proj/a.txt", "old")
	project := b.path("proj")
	for name, test := range map[string]struct {
		meta map[string]any
		data string
		want string
	}{
		"name":    {upload("../a", "x"), "x", "Invalid filename"},
		"size":    {upload("a", "x", "sizeBytes", -1), "x", "Invalid sizeBytes"},
		"outside": {upload("a", "x", "projectPath", project, "targetDir", "../other"), "x", "Invalid targetDir"},
		"a file":  {upload("a", "x", "targetDir", b.path("proj", "a.txt")), "x", "Unable to prepare target directory"},
	} {
		if lines := b.send("file-transfer", test.meta, test.data); string(lines[0]) != js.Stringify(test.want) {
			t.Errorf("%s: says %s", name, lines)
		}
	}
	for name, test := range map[string]struct {
		meta map[string]any
		data string
		want string
	}{
		"sum":   {upload("a.txt", "new", "projectPath", project, "sha256", sum("other"), "overwrite", "replace"), "new", "checksum_mismatch"},
		"short": {upload("a.txt", "new", "projectPath", project, "overwrite", "replace"), "ne", "size_mismatch"},
		"long":  {upload("a.txt", "new", "projectPath", project, "overwrite", "replace"), "newer", "size_overflow"},
	} {
		lines := b.send("file-transfer", test.meta, test.data)
		if code, _ := lines[1].Fields("error")[0].String(); code != test.want {
			t.Errorf("%s: says %s", name, lines)
		}
	}
	b.has("proj", "a.txt: old")
}

func TestAnUploadThatIsGivenUpLeavesNothing(t *testing.T) {
	b := start(t)
	data := long("x", 300_000)
	stream, err := b.open(b.lane, "file-transfer", upload("a", data, "targetDir", b.path("to")))
	b.must(err)
	b.line(stream)
	stream.Write([]byte(data[:200_000]))
	until(t, "the part", func() bool { items, _ := os.ReadDir(b.path("to")); return len(items) == 1 })
	stream.Cancel(nil)
	until(t, "its end", func() bool { items, _ := os.ReadDir(b.path("to")); return len(items) == 0 })
}

// A link where a file is saved must not have another file written.
func TestAnUploadReplacesALinkAndNotItsFile(t *testing.T) {
	b := start(t)
	secret := b.write("secret", "secret")
	b.link(secret, "proj/a")
	b.send("file-transfer", upload("a", "new", "projectPath", b.path("proj"), "overwrite", "replace"), "new")
	b.has("proj", "a: new")
	b.must(os.Remove(b.path("proj", "a")))
	b.link(b.path("nowhere"), "proj/a")
	b.send("file-transfer", upload("a", "new", "projectPath", b.path("proj")), "new")
	b.has("proj", "a: ", "a (1): new")
	if data, _ := os.ReadFile(secret); string(data) != "secret" {
		t.Errorf("the other file has %q", data)
	}
}

func TestAsksOnlyForUploadsToTheInbox(t *testing.T) {
	b := start(t)
	b.settings.Ask = true
	var asked atomic.Int32
	b.Ask = func(_ context.Context, offer Offer, device devices.Device) bool {
		asked.Add(1)
		return offer.Name == "a" && offer.Size == 1 && device.Name == "Phone"
	}
	b.send("file-transfer", upload("a", "x", "targetDir", b.path("other")), "x")
	if asked.Load() != 0 {
		t.Error("asks about a folder that the device chose")
	}
	b.send("file-transfer", upload("a", "x"), "x")
	// The same folder by another path is still the inbox.
	b.send("file-transfer", upload("a", "x", "targetDir", b.path("other", "..", "inbox")), "x")
	lines := b.send("file-transfer", upload("b", "x"), "x")
	says(t, lines[0], `{"ok":false,"error":"declined","message":"Inbox transfer declined or timed out"}`)
	if b.has("inbox", "a: x", "a (1): x"); asked.Load() != 3 {
		t.Errorf("asked %d times", asked.Load())
	}
	b.Ask = nil
	lines = b.send("file-transfer", upload("a", "x"), "x")
	says(t, lines[0], `{"ok":false,"error":"declined","message":"Host requires confirmation for inbox transfers"}`)
}

// A disk such as that of a memory stick gives no file a second name.
func TestClaimsANameWithoutLinks(t *testing.T) {
	b := start(t)
	folder, err := openFolder(b.path("to"))
	b.must(err)
	defer folder.Close()
	b.write("to/part", "new")
	b.write("to/a", "old")
	b.must(os.Mkdir(b.path("to", "b"), 0o777))
	for name, want := range map[string]error{"a": os.ErrExist, "b": os.ErrExist, "c": nil} {
		if err := folder.claim("part", name); err != want {
			t.Errorf("%s: %v", name, err)
		}
	}
	b.has("to", "a: old", "b: ", "c: new")
}

func dropped(id, name, data string, more ...any) map[string]any {
	meta := upload(name, data, more...)
	delete(meta, "op")
	meta["transferId"] = id
	return meta
}

func TestTheInboxTakesAFile(t *testing.T) {
	b := start(t)
	data := long("0123456789", 50_000)
	for _, as := range []string{"a.txt", "a (1).txt"} {
		lines := b.send("inbox", dropped("t1", "a.txt", data), data)
		says(t, lines[0], `{"ok":true,"resumeOffset":0}`)
		says(t, lines[1], fmt.Sprintf(`{"done":true,"savedName":"%s","bytesWritten":%d,"sha256":"%s"}`, as, len(data), sum(data)))
	}
	b.has("inbox", "a.txt: "+data, "a (1).txt: "+data)
	until(t, "the end", func() bool { return b.Active() == 0 })
	if got := b.Recent(); len(got) != 2 || got[0].Name != "a (1).txt" || got[0].From != "Phone" || got[0].Path != b.path("inbox", "a (1).txt") || len(b.got) != 2 {
		t.Errorf("knows of %+v", got)
	}
	for i := range 12 {
		b.send("inbox", dropped("t1", fmt.Sprint(i), ""), "")
	}
	if got := b.Recent(); len(got) != mostRecent || got[0].Name != "11" {
		t.Errorf("knows of %d", len(got))
	}
}

// stop sends a part of a file and is then gone.
func (b *bench) stop(on *lane.Mux, meta map[string]any, part string) {
	b.t.Helper()
	stream, err := b.open(on, "inbox", meta)
	b.must(err)
	b.line(stream)
	stream.Write([]byte(part))
	name := b.path("inbox", unfinished+meta["transferId"].(string)+".part")
	until(b.t, "the part", func() bool { info, err := os.Stat(name); return err == nil && info.Size() >= int64(len(part)) })
	stream.Cancel(nil)
	until(b.t, "its end", func() bool { return b.Active() == 0 })
}

func TestTheInboxGoesOnWithAFile(t *testing.T) {
	b := start(t)
	data := long("0123456789", 30_000)
	b.stop(b.lane, dropped("t1", "a", data), data[:200_000])
	lines := b.send("inbox", dropped("t1", "a", data), data)
	says(t, lines[0], `{"ok":true,"resumeOffset":200000}`)
	b.has("inbox", "a: "+data)

	// Only the device that began it, and only with the same file.
	b.stop(b.lane, dropped("t1", "b", data), data[:100])
	b.device.ID = "d2"
	lines = b.send("inbox", dropped("t1", "b", data), data)
	says(t, lines[0], `{"ok":true,"resumeOffset":0}`)
	b.stop(b.lane, dropped("t1", "c", data), data[:100])
	other := long("x", len(data))
	lines = b.send("inbox", dropped("t1", "c", other), other)
	says(t, lines[0], `{"ok":true,"resumeOffset":0}`)
	b.has("inbox", "a: "+data, "b: "+data, "c: "+other)
}

func TestTheInboxChecksAFile(t *testing.T) {
	b := start(t)
	lines := b.send("inbox", dropped("t1", "a", "text"), "TEXT")
	says(t, lines[1], `{"done":false,"error":"hash_mismatch","message":"*"}`)
	lines = b.send("inbox", dropped("t1", "a", "text"), "textual")
	says(t, lines[1], `{"done":false,"error":"size_overflow","message":"*"}`)
	b.has("inbox")
	// What is missing can still come.
	lines = b.send("inbox", dropped("t1", "a", "text"), "te")
	says(t, lines[1], `{"done":false,"error":"size_mismatch","message":"Expected 4 bytes, received 2"}`)
	says(t, b.send("inbox", dropped("t1", "a", "text"), "text")[0], `{"ok":true,"resumeOffset":2}`)
	b.has("inbox", "a: text")
	for want, meta := range map[string]map[string]any{
		"Inbox offer has an invalid transferId":                     dropped("../t1", "a", ""),
		"Inbox offer filename is invalid or unsafe":                 dropped("t1", "a/b", ""),
		"Inbox offer sizeBytes must be a non-negative safe integer": dropped("t1", "a", "", "sizeBytes", 1.5),
		"Inbox offer sha256 must be a 64-character hex digest":      dropped("t1", "a", "", "sha256", "a"),
		"Inbox offer mimeType is invalid":                           dropped("t1", "a", "", "mimeType", nil),
	} {
		if text, _ := b.send("inbox", meta, "")[0].Fields("message")[0].String(); text != want {
			t.Errorf("says %q, not %q", text, want)
		}
	}
	b.has("inbox", "a: text")
}

// Somebody else who can write in the folder must not lead the inbox to another file.
func TestTheInboxFollowsNoLink(t *testing.T) {
	for _, ending := range []string{".part", ".part.json"} {
		b := start(t)
		secret := b.write("secret", "secret")
		b.link(secret, "inbox/"+unfinished+"t1"+ending)
		says(t, b.send("inbox", dropped("t1", "a", "text"), "text")[0],
			`{"ok":false,"error":"io_error","message":"Refusing to follow symbolic link inside inbox"}`)
		if data, _ := os.ReadFile(secret); string(data) != "secret" {
			t.Errorf("the other file has %q", data)
		}
	}
}

func TestTheInboxLeavesRoomOnTheDisk(t *testing.T) {
	b := start(t)
	b.settings.Spare = 1000
	var free atomic.Uint64
	b.Free = func(string) uint64 { return free.Load() }
	data := long("x", 500)
	for room, ok := range map[uint64]bool{0: false, 499: false, 1499: false, 1500: true} {
		free.Store(room)
		line := b.send("inbox", dropped("t1", "a", data), data)[0]
		if code, _ := line.Fields("error")[0].String(); line.Fields("ok")[0].IsTrue() != ok || !ok && code != "disk_full" {
			t.Errorf("with room for %d it says %s", room, line)
		}
	}
}

func TestTheInboxAsks(t *testing.T) {
	b := start(t)
	b.settings.Ask = true
	says(t, b.send("inbox", dropped("t1", "a", "x"), "x")[0],
		`{"ok":false,"error":"declined","message":"Host requires confirmation for inbox transfers"}`)
	b.Ask = answer(false)
	says(t, b.send("inbox", dropped("t1", "a", "x"), "x")[0],
		`{"ok":false,"error":"declined","message":"Inbox transfer declined or timed out"}`)
	// No answer is a no.
	b.Patience = 20 * time.Millisecond
	b.Ask = func(ctx context.Context, _ Offer, _ devices.Device) bool { <-ctx.Done(); return false }
	says(t, b.send("inbox", dropped("t1", "a", "x"), "x")[0],
		`{"ok":false,"error":"declined","message":"Inbox transfer declined or timed out"}`)
	b.has("inbox")
	// A device that gives up takes its question along.
	b.Patience = time.Minute
	gone := make(chan struct{})
	b.Ask = func(ctx context.Context, _ Offer, _ devices.Device) bool { <-ctx.Done(); close(gone); return true }
	stream, err := b.open(b.lane, "inbox", dropped("t1", "a", "x"))
	b.must(err)
	until(t, "the question", func() bool { return b.Active() == 1 })
	stream.Cancel(nil)
	<-gone
	until(t, "its end", func() bool { return b.Active() == 0 })
	b.has("inbox")
	b.Ask = answer(true)
	b.send("inbox", dropped("t1", "a", "x"), "x")
	b.has("inbox", "a: x")
}

func TestTheInboxTakesSomeFilesAtOnce(t *testing.T) {
	b := start(t)
	var open []*lane.Stream
	for i := range mostSending {
		stream, err := b.open(b.lane, "inbox", dropped(fmt.Sprint("t", i), "a", "x"))
		b.must(err)
		b.line(stream)
		open = append(open, stream)
	}
	_, err := b.open(b.lane, "inbox", dropped("more", "a", "x"))
	refuses(t, err, "busy: Device exceeded maximum concurrent inbox transfers (8)")
	// Another device has places of its own, and may not take the same file at the same time.
	other := b.connect(func() devices.Device { return devices.Device{ID: "d2"} })
	stream, err := b.open(other, "inbox", dropped("t0", "a", "x"))
	b.must(err)
	says(t, b.line(stream), `{"ok":false,"error":"busy","message":"Transfer t0 is already in progress"}`)
	open[0].Cancel(nil)
	until(t, "a place", func() bool { return b.Active() == mostSending-1 })
	until(t, "the file", func() bool { return b.send("inbox", dropped("more", "a", "x"), "x")[0].Fields("ok")[0].IsTrue() })
}

// A device that reads nothing of a big file must not have all of it in memory.
func TestAFileIsReadAsFastAsItIsTaken(t *testing.T) {
	b := start(t)
	path := b.write("big", "")
	b.must(os.Truncate(path, 64<<20))
	stream, err := b.open(b.lane, "file-transfer", map[string]any{"op": "pull-file", "path": path})
	b.must(err)
	b.line(stream)
	time.Sleep(50 * time.Millisecond)
	b.must(os.Truncate(path, 1<<20))
	n, err := io.Copy(io.Discard, stream)
	if most := int64(1<<20 + lane.DefaultWindow + 2*channel.BytesPerFrame); err == nil || n > most {
		t.Errorf("%d bytes were sent, with %v", n, err)
	}
}
