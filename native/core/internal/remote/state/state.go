// Package state keeps the small JSON files of the remote connection, which the app reads and writes
// too while this program is off.
package state

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/kettuai/kettu/native/core/internal/disk"
	"github.com/kettuai/kettu/native/core/internal/js"
)

const (
	// writeAfter gathers the changes of a moment into one write.
	writeAfter = 500 * time.Millisecond
	// retryAfter is the first wait after a write that failed, which doubles up to retryMost.
	retryAfter = 5 * time.Second
	retryMost  = time.Minute
)

// Log takes a line for the app's log, in English. level is info, warn or error.
type Log func(level, text string)

// File is one state file. Its data is asked for only as it is written.
type File struct {
	// Wait is how long changes are gathered before they are written, and Compact leaves out the space
	// between them. Both may be set once the file is open.
	Wait    time.Duration
	Compact bool

	name string
	log  Log
	data func() any

	mu      sync.Mutex
	timer   *time.Timer
	changed bool
	failed  int
	// newer is set for a file of a newer version of the app, which is never written over.
	newer bool

	writing sync.Mutex
}

// Open reads the file, whose version has to be 1, and gives `read` its fields. A file that cannot
// be understood, as when read returns what is wrong with it, is set aside, and all starts empty.
// data gives what is to be written; it is called from any goroutine.
func Open(name string, log Log, data func() any, read func(js.Object) (problem string)) (*File, error) {
	f := &File{Wait: writeAfter, name: name, log: log, data: data}
	text, err := os.ReadFile(name)
	if errors.Is(err, fs.ErrNotExist) {
		return f, nil
	}
	if err != nil {
		return nil, err
	}
	value, err := js.Parse(text)
	if err != nil {
		return f, f.setAside("it is not valid JSON")
	}
	fields := value.Object()
	if fields == nil {
		return f, f.setAside("not a JSON object")
	}
	version, ok := fields["version"].SafeInteger()
	if !ok || version < 1 {
		return f, f.setAside("missing or invalid version")
	}
	if version > 1 {
		f.newer = true
		log("warn", fmt.Sprintf("%s has version %d, newer than this app understands (1); it is left untouched and changes are not saved this run", filepath.Base(name), version))
		return f, nil
	}
	if problem := read(fields); problem != "" {
		return f, f.setAside(problem)
	}
	return f, nil
}

func (f *File) setAside(problem string) error {
	stamp := time.Now().UTC().Format("2006-01-02T15-04-05.000Z")
	aside := f.name + ".corrupt-" + strings.ReplaceAll(stamp, ".", "-") + ".json"
	if err := disk.Rename(f.name, aside); err != nil {
		return err
	}
	f.log("error", fmt.Sprintf("%s could not be read (%s); it is kept as %s and Kettu started from an empty state",
		filepath.Base(f.name), problem, filepath.Base(aside)))
	return nil
}

// Changed has the file written in a moment.
func (f *File) Changed() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.newer {
		return
	}
	f.failed = 0
	if !f.changed || f.timer == nil {
		f.changed = true
		f.after(f.Wait)
	}
}

func (f *File) after(wait time.Duration) {
	if f.timer != nil {
		f.timer.Stop()
	}
	f.timer = time.AfterFunc(wait, func() { f.Flush() })
}

// Flush writes what changed now, and returns once it is on the disk. What cannot be written is tried
// again later.
func (f *File) Flush() error {
	f.writing.Lock()
	defer f.writing.Unlock()
	f.mu.Lock()
	changed := f.changed
	f.changed = false
	if f.timer != nil {
		f.timer.Stop()
		f.timer = nil
	}
	f.mu.Unlock()
	if !changed {
		return nil
	}
	form := jsontext.WithIndent("  ")
	if f.Compact {
		form = jsontext.Multiline(false)
	}
	text, err := json.Marshal(f.data(), js.Lenient, form)
	if err == nil {
		err = disk.Replace(f.name, append(text, '\n'))
	}
	if err == nil {
		return nil
	}
	f.log("error", fmt.Sprintf("Could not write %s: %v", f.name, err))
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.changed { // Otherwise a later change has its own write coming.
		f.changed = true
		f.after(min(retryMost, retryAfter<<min(f.failed, 10)))
		f.failed++
	}
	return err
}
