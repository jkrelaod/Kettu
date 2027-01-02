package transfer

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAProjectIsNotLeft(t *testing.T) {
	b := start(t)
	b.write("proj/a.txt", "a")
	b.write("proj/src/b.txt", "b")
	b.write("proj/..dots/c.txt", "c")
	secret := b.write("other/secret.txt", "s")
	b.link(b.path("other"), "proj/out")
	b.link("src", "proj/in")
	b.link(secret, "proj/one")
	b.link("nowhere", "proj/gone")
	b.link(b.path("proj"), "same")
	project := b.path("proj")
	for _, test := range []struct {
		path, project, real string
		err                 error
	}{
		{path: "a.txt", real: "proj/a.txt"},
		{path: "./src/../a.txt", real: "proj/a.txt"},
		{path: ".", real: "proj"},
		{path: "..dots/c.txt", real: "proj/..dots/c.txt"},
		{path: "in/b.txt", real: "proj/src/b.txt"},
		{path: "a.txt", project: b.path("same"), real: "proj/a.txt"},
		{path: "..", err: ErrPath},
		{path: "../other/secret.txt", err: ErrPath},
		{path: "../proj-2/a.txt", err: ErrPath},
		{path: "src/../../other/secret.txt", err: ErrPath},
		{path: "", err: ErrPath},
		{path: "a.txt\x00", err: ErrPath},
		{path: "a.txt", project: " ", err: ErrPath},
		{path: "a.txt", project: "a\x00", err: ErrPath},
		{path: "out/secret.txt", err: ErrOutside},
		{path: "out", err: ErrOutside},
		{path: "one", err: ErrOutside},
		{path: "missing", err: fs.ErrNotExist},
		{path: "a.txt/b", err: fs.ErrNotExist},
		{path: "gone", err: fs.ErrNotExist},
		{path: "a.txt", project: b.path("missing"), err: fs.ErrNotExist},
		// A path from the root is the owner's own choice.
		{path: secret, real: "other/secret.txt"},
		{path: b.path("proj", "out", "secret.txt"), real: "proj/out/secret.txt"},
	} {
		within := test.project
		if within == "" {
			within = project
		}
		place, err := Find(test.path, within)
		if !errors.Is(err, test.err) || err == nil && place.Real != b.path(filepath.FromSlash(test.real)) {
			t.Errorf("%q in %q leads to %q with %v", test.path, within, place.Real, err)
		}
	}
}

func TestTheHomeFolderHasAShortName(t *testing.T) {
	b := start(t)
	t.Setenv("HOME", b.folder)
	t.Setenv("USERPROFILE", b.folder)
	for path, want := range map[string]string{"~": b.folder, "~/a": b.path("a"), `~\a`: b.path("a")} {
		if place, err := Find(path, ""); err != nil || strings.TrimRight(place.Real, `/\`) != want {
			t.Errorf("%s leads to %s with %v", path, place.Real, err)
		}
	}
	if _, err := Find("~other/a", ""); err != ErrPath {
		t.Errorf("the home of another is read: %v", err)
	}
}

func TestOpensOnlyFiles(t *testing.T) {
	b := start(t)
	path := b.write("proj/a.txt", "text")
	at := time.Unix(1_700_000_000, 123_456_000)
	b.must(os.Chtimes(path, at, at))
	file, err := Open("a.txt", b.path("proj"))
	b.must(err)
	if file.Name != "a.txt" || file.Info.Size() != 4 || Milliseconds(file.Info.ModTime()) != 1_700_000_000_123.456 {
		t.Errorf("opens %s of %d bytes from %v", file.Name, file.Info.Size(), Milliseconds(file.Info.ModTime()))
	}
	// It may go while it is read.
	b.must(os.Remove(path))
	data := make([]byte, 4)
	if file.Read(data); string(data) != "text" {
		t.Errorf("reads %q", data)
	}
	file.Close()
	if _, err := Open(".", b.path("proj")); err != ErrFolder {
		t.Errorf("a folder gives %v", err)
	}
	b.write("proj/a.txt", "text")
	if _, err := Open(path+string(filepath.Separator), ""); err == nil {
		t.Error("a file is read as a folder")
	}
}

func TestAGrantedFileIsNoLink(t *testing.T) {
	b := start(t)
	path := b.write("a.png", "picture")
	file, err := OpenGranted(path)
	b.must(err)
	file.Close()
	b.must(os.Remove(path))
	b.link(b.write("secret", "secret"), "a.png")
	if _, err := OpenGranted(path); err == nil {
		t.Error("a link that came later is followed")
	}
}

func TestNamesThatAreSafe(t *testing.T) {
	for _, name := range []string{"a", "a.txt", ".env", "中文 名.md", "a (1).txt", "con-fig", "com10.log", "nulls",
		strings.Repeat("é", 127), "~x", "a..b", "-rf"} {
		if !isName(name) {
			t.Errorf("%q is refused", name)
		}
	}
	for _, name := range []string{"", ".", "..", "a/b", `a\b`, "../a", "C:a", "a:b", " a", "a ", "a.", "a\x00", "a\nb", "a\x7f",
		"con", "CON.txt", "aux.a.b", "Lpt1", "com9.log", "a?", "a*", `a"`, "a|b", "<a>", "a\u202egnp.exe", "a\u2066b",
		"\u00a0a", ".kettu-drop-a.part", strings.Repeat("é", 128)} {
		if isName(name) {
			t.Errorf("%q is taken", name)
		}
	}
}

func TestNumbersNames(t *testing.T) {
	for _, test := range []struct {
		name string
		n    int
		want string
	}{
		{"a.txt", 0, "a.txt"},
		{"a.txt", 1, "a (1).txt"},
		{"a.tar.gz", 2, "a.tar (2).gz"},
		{".env", 1, ".env (1)"},
		{"none", 12, "none (12)"},
		{strings.Repeat("a", 251) + ".txt", 1, strings.Repeat("a", 247) + " (1).txt"},
		// No character is cut in two.
		{strings.Repeat("é", 125) + "a.txt", 1, strings.Repeat("é", 123) + " (1).txt"},
	} {
		if got := numbered(test.name, test.n); got != test.want {
			t.Errorf("%s gets %s", test.name, got)
		}
	}
}
