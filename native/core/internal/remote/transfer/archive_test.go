package transfer

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/iotest"
	"time"

	"github.com/kettuai/kettu/native/core/internal/remote/texts"
)

// pack is an archive of what paths lead to.
func (b *bench) pack(paths ...string) (*Archive, error) {
	b.t.Helper()
	var places []Place
	for _, path := range paths {
		place, err := Find(path, b.path("proj"))
		b.must(err)
		places = append(places, place)
	}
	return Pack(places)
}

// inside reads an archive as others do, as "name: text".
func (b *bench) inside(archive io.Reader) (list []string) {
	b.t.Helper()
	data, err := io.ReadAll(archive)
	b.must(err)
	read, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	b.must(err)
	for _, file := range read.File {
		one, err := file.Open()
		b.must(err)
		text, err := io.ReadAll(one)
		b.must(err) // Its sum and sizes are right too.
		list = append(list, file.Name+": "+string(text))
	}
	return list
}

func TestPacksFilesAndFolders(t *testing.T) {
	b := start(t)
	b.write("proj/a.txt", "a")
	b.write("proj/src/b.txt", "b")
	b.write("proj/src/deep/a.txt", "deep")
	b.write("proj/ü/中.txt", "u")
	b.must(os.Mkdir(b.path("proj", "src", "empty"), 0o777))
	b.write("other/a.txt", "other")
	for _, test := range []struct {
		paths, want []string
		name        string
	}{
		{[]string{"src"}, []string{"src/b.txt: b", "src/deep/a.txt: deep", "src/empty/: "}, "src.zip"},
		{[]string{"a.txt"}, []string{"a.txt: a"}, "a.txt.zip"},
		{[]string{"src/deep/a.txt", "a.txt"}, []string{"src/deep/a.txt: deep", "a.txt: a"}, "kettu-archive.zip"},
		{[]string{"a.txt", "a.txt", "./a.txt"}, []string{"a.txt: a"}, "a.txt.zip"},
		{[]string{"ü/中.txt", b.path("other", "a.txt")}, []string{"proj/ü/中.txt: u", "other/a.txt: other"}, "kettu-archive.zip"},
	} {
		archive, err := b.pack(test.paths...)
		b.must(err)
		count := archive.Len()
		if got := b.inside(archive); !slices.Equal(got, test.want) || count != len(got) || archive.name != test.name {
			t.Errorf("%q gives %s with %d: %q", test.paths, archive.name, count, got)
		}
	}
}

func TestLinksAreLeftOutOfAnArchive(t *testing.T) {
	b := start(t)
	b.write("proj/src/a.txt", "a")
	b.write("other/secret", "secret")
	b.link(b.path("other"), "proj/src/out")
	b.link(b.path("other", "secret"), "proj/src/one")
	b.link("..", "proj/src/round")
	archive, err := b.pack("src")
	b.must(err)
	if got := b.inside(archive); !slices.Equal(got, []string{"src/a.txt: a"}) {
		t.Errorf("has %q", got)
	}
}

// Two files get one name when a name has characters that no archive has, or on the disks of Windows.
func TestFilesOfOneNameStayApart(t *testing.T) {
	a := &Archive{names: map[string]string{}, limit: long32}
	for _, file := range [][2]string{{"/1", "a/x.txt"}, {"/2", "a/x.txt"}, {"/1", "a/x.txt"}, {"/3", "a/x.txt"},
		{"/4", "b/"}, {"/5", "b/"}, {"/6", "a.b/none"}, {"/7", "a.b/none"}} {
		if err := a.enter(file[0], entry{name: file[1]}); err != nil {
			t.Fatal(err)
		}
	}
	var names []string
	for _, e := range a.entries {
		names = append(names, e.name)
	}
	if want := []string{"a/x.txt", "a/x (2).txt", "a/x (3).txt", "b/", "b (2)/", "a.b/none", "a.b/none (2)"}; !slices.Equal(names, want) {
		t.Errorf("they are called %q", names)
	}
}

func TestAnArchiveIsReadInAnyParts(t *testing.T) {
	b := start(t)
	b.write("proj/src/a", long("a", 100_000))
	b.write("proj/src/b", "")
	b.write("proj/src/c", "c")
	whole, err := b.pack("src")
	b.must(err)
	want, err := io.ReadAll(whole)
	b.must(err)
	for name, by := range map[string]func(io.Reader) io.Reader{"one": iotest.OneByteReader, "half": iotest.HalfReader} {
		archive, err := b.pack("src")
		b.must(err)
		if got, err := io.ReadAll(by(archive)); err != nil || !bytes.Equal(got, want) {
			t.Errorf("read by %s it has %d bytes of %d, with %v", name, len(got), len(want), err)
		}
	}
}

// From four gigabytes on the format has other fields. A lower limit has them written for small files.
func TestTheLongerFieldsOfAnArchive(t *testing.T) {
	b := start(t)
	b.write("proj/src/a", long("a", 5000))
	b.write("proj/src/b", "b")
	archive, err := b.pack("src")
	b.must(err)
	archive.limit = 1000
	if got := b.inside(archive); !slices.Equal(got, []string{"src/a: " + long("a", 5000), "src/b: b"}) {
		t.Errorf("has %d files", len(got))
	}

	e := entry{name: "a", path: "a", size: long32 + 5, offset: long32 + 7}
	a := &Archive{entries: []entry{e}, at: 1, list: long32 + 9, offset: long32 + 9}
	a.enlist(&a.entries[0])
	list := slices.Clone(a.waiting)
	a.end()
	end := a.waiting
	field := record(nil).shorts(longID, 24).longs(e.size, e.size, e.offset)
	if !bytes.HasSuffix(list, field) || !bytes.Equal(list[20:28], bytes.Repeat([]byte{0xff}, 8)) {
		t.Errorf("the list has %x", list)
	}
	where := record(nil).longs(1, 1, int64(len(list)), long32+9)
	if !bytes.Contains(end, where) || !bytes.Contains(end, record(nil).ints(0x07064b50, 0).longs(long32+9+int64(len(list))).ints(1)) {
		t.Errorf("the end has %x", end)
	}
}

func TestAFileThatGrowsPastTheLimit(t *testing.T) {
	b := start(t)
	path := b.write("proj/a", long("a", 500))
	archive, err := b.pack("a")
	b.must(err)
	archive.limit = 1000
	b.must(os.WriteFile(path, []byte(long("a", 2000)), 0o666))
	if _, err := io.ReadAll(archive); !Grew(err) {
		t.Errorf("fails with %v", err)
	} else if told := err.(*ArchiveError).For(&texts.Texts{}); told.Message != "remote.archiveFileGrew" {
		t.Errorf("says %s", told.Message)
	}
	// Below the limit it may be another than it was.
	if archive, err = b.pack("a"); err == nil {
		b.must(os.WriteFile(path, []byte("short"), 0o666))
		if got := b.inside(archive); !slices.Equal(got, []string{"a: short"}) {
			t.Errorf("has %q", got)
		}
	}
}

func TestWhatIsTooMuchForAnArchive(t *testing.T) {
	b := start(t)
	path := b.path("proj", "deep")
	for range deepest + 1 {
		path = filepath.Join(path, "d")
	}
	b.must(os.MkdirAll(path, 0o777))
	_, err := b.pack("deep")
	if failed, ok := errors.AsType[*ArchiveError](err); !ok || failed.Code != tooDeep || failed.For(nil).Code != "invalid_params" {
		t.Errorf("fails with %v", err)
	}
	a := &Archive{names: map[string]string{}, entries: make([]entry, mostEntries)}
	err = a.enter("x", entry{name: "x"})
	if failed, ok := errors.AsType[*ArchiveError](err); !ok || failed.Code != tooMany {
		t.Errorf("fails with %v", err)
	}
}

func TestAFileThatIsGoneBeforeItIsPacked(t *testing.T) {
	b := start(t)
	b.write("proj/src/a", "a")
	gone := b.write("proj/src/b", "b")
	archive, err := b.pack("src")
	b.must(err)
	b.must(os.Remove(gone))
	_, err = io.ReadAll(archive)
	failed, ok := errors.AsType[*ArchiveError](err)
	if !ok || failed.Code != "ENOENT" || failed.Name != "src/b" {
		t.Errorf("fails with %v", err)
	}
	if _, again := archive.Read(make([]byte, 1)); again != err {
		t.Errorf("and then with %v", again)
	}
	archive.Close()
}

// The format knows the years from 1980 to 2107, and every other second.
func TestDatesInAnArchive(t *testing.T) {
	for at, want := range map[string]string{
		"1970-03-04 05:06:07": "1980-03-04 05:06:06",
		"2024-02-29 23:59:59": "2024-02-29 23:59:58",
		"2200-05-06 07:08:10": "2107-05-06 07:08:10",
	} {
		given, _ := time.ParseInLocation(time.DateTime, at, time.Local)
		clock, day := stamp(given)
		got := fmt.Sprintf("%04d-%02d-%02d %02d:%02d:%02d", day>>9+1980, day>>5&15, day&31, clock>>11, clock>>5&63, clock&31*2)
		if got != want {
			t.Errorf("%s is written as %s", at, got)
		}
	}
}
