package web

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/gzip"
)

// shortFor is how long a file's compressed bytes are kept after they were last asked for.
const shortFor = 10 * time.Minute

// folder has the files of a folder by their paths in a URL. They are looked for once, so that no request
// reaches the disk by its path.
type folder struct {
	root  string
	types map[string]string

	mu    sync.Mutex
	files map[string]*file
}

// file is one that is served, with what was found out of it.
type file struct {
	name string
	// kind is its media type.
	kind string

	mu sync.Mutex
	// of is the file as the rest was read from it.
	of  os.FileInfo
	tag string
	// short is nil when it was not compressed, and empty when that does not make it shorter.
	short []byte
	drop  *time.Timer
}

// get gives the files, or why there are none.
func (f *folder) get() (map[string]*file, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.files != nil {
		return f.files, nil
	}
	if f.root == "" {
		return nil, fs.ErrNotExist
	}
	files := map[string]*file{}
	err := filepath.WalkDir(f.root, func(name string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() { // A link could lead anywhere.
			return err
		}
		below, err := filepath.Rel(f.root, name)
		if err != nil {
			return err
		}
		kind := f.types[strings.ToLower(filepath.Ext(name))]
		if kind == "" {
			kind = "application/octet-stream"
		}
		files["/"+filepath.ToSlash(below)] = &file{name: name, kind: kind}
		return nil
	})
	if err != nil {
		return nil, err
	}
	f.files = files
	return files, nil
}

// text are the types that are worth compressing. Other images and fonts are compressed already.
var text = regexp.MustCompile(`^(?:text/|application/(?:json|manifest\+json)|image/svg\+xml)`)

// current forgets what was found out of the file when it is another one by now. mu is held.
func (f *file) current(info os.FileInfo) {
	if f.of == nil || !os.SameFile(f.of, info) || f.of.Size() != info.Size() || !f.of.ModTime().Equal(info.ModTime()) {
		f.of, f.tag, f.short = info, "", nil
	}
}

// etag names what the file says, since an update may leave its size and time as they were. It is a weak one,
// because it is the same for the compressed file.
func (f *file) etag(info os.FileInfo) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.current(info); f.tag == "" {
		from, err := os.Open(f.name)
		if err != nil {
			return "", err
		}
		defer from.Close()
		sum := sha256.New()
		if _, err := io.Copy(sum, from); err != nil {
			return "", err
		}
		f.tag = `W/"` + hex.EncodeToString(sum.Sum(nil))[:24] + `"`
	}
	return f.tag, nil
}

// compressed is the file with gzip, the only one that browsers take without TLS; nil when that is not
// shorter. Those who ask at the same time wait for one of them.
func (f *file) compressed(info os.FileInfo) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.current(info); f.short == nil {
		plain, err := os.ReadFile(f.name)
		if err != nil {
			return nil, err
		}
		var short bytes.Buffer
		to := gzip.NewWriter(&short)
		to.Write(plain)
		to.Close()
		f.short = []byte{}
		if short.Len() < len(plain) {
			f.short = bytes.Clone(short.Bytes())
		}
	}
	// A browser asks for all of them once, and then keeps most for a year.
	if f.drop == nil {
		f.drop = time.AfterFunc(shortFor, func() {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.short = nil
		})
	} else {
		f.drop.Reset(shortFor)
	}
	if len(f.short) == 0 {
		return nil, nil
	}
	return f.short, nil
}

// named are the files whose names have a hash of what they say, as the build gives most of them. Of a
// folder below, as that of the PDF viewer, none has one.
var named = regexp.MustCompile(`^/assets/[^/]+-(?:[0-9a-f]{6,}|[A-Za-z0-9_-]{8})\.[A-Za-z0-9]+$`)

// isPage tells whether a path that has no file may be one of the web client's own pages.
func isPage(at string) bool { return !strings.HasPrefix(at, "/api/") && len(path.Ext(at)) <= 1 }
