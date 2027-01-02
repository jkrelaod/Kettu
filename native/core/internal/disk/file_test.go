package disk

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestAnOpenFileCanGo(t *testing.T) {
	name := filepath.Join(t.TempDir(), "a.txt")
	if err := os.WriteFile(name, []byte("text"), 0o666); err != nil {
		t.Fatal(err)
	}
	file, err := Open(name)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err := Rename(name, name+"2"); err != nil {
		t.Errorf("it cannot be moved: %v", err)
	}
	if err := os.Remove(name + "2"); err != nil {
		t.Errorf("it cannot be deleted: %v", err)
	}
	if data, err := io.ReadAll(file); err != nil || string(data) != "text" {
		t.Errorf("reads %q with %v", data, err)
	}
}

// The date of a file can be set to any, but not when that was done.
func TestChangedAt(t *testing.T) {
	name := filepath.Join(t.TempDir(), "a.txt")
	before := time.Now().Add(-5 * time.Second)
	if err := os.WriteFile(name, nil, 0o666); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(name, time.Unix(1e9, 0), time.Unix(1e9, 0)); err != nil {
		t.Fatal(err)
	}
	file, err := Open(name)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if at := ChangedAt(file); at.Before(before) || at.After(time.Now().Add(5*time.Second)) {
		t.Errorf("changed at %v", at)
	}
}

func TestCodesAreThoseOfUnix(t *testing.T) {
	name := filepath.Join(t.TempDir(), "a")
	_, missing := Open(name)
	if err := WriteNew(name, nil); err != nil {
		t.Fatal(err)
	}
	exists := WriteNew(name, nil)
	for want, err := range map[string]error{"ENOENT": missing, "EEXIST": exists, "": errors.New("another")} {
		if got := Code(err); got != want {
			t.Errorf("%v is %q, not %q", err, got, want)
		}
	}
}
