package transfer

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/kettuai/kettu/native/core/internal/disk"
	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/channel"
	"github.com/kettuai/kettu/native/core/internal/remote/lane"
	"github.com/kettuai/kettu/native/core/internal/remote/rpc"
)

const (
	// mostNames is how many names are tried for a file.
	mostNames = 10_000
	// onlyMine is what others may do with a file that came from a device: nothing.
	onlyMine = 0o600
)

// folder is where files are saved. What is done in it stays in it, whatever its names lead to.
type folder struct {
	*os.Root
	path string
}

// openFolder opens a folder, and makes it first when there is none.
func openFolder(path string) (*folder, error) {
	if err := os.MkdirAll(path, 0o777); err != nil {
		return nil, err
	}
	path, err := realPath(path)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	return &folder{root, path}, nil
}

// drop deletes files that are of no use any more, as far as they are there.
func (f *folder) drop(names ...string) {
	for _, name := range names {
		disk.Retry(func() error { return f.Remove(name) })
	}
}

// place gives a file that is whole its name, or the next one that is free. Nothing is ever written over.
func (f *folder) place(part, name string) (string, error) {
	for n := range mostNames {
		as := numbered(name, n)
		// A second name for the file, which fails when something has that already.
		err := f.Link(part, as)
		if err == nil {
			f.drop(part)
		} else if !errors.Is(err, fs.ErrExist) {
			err = f.claim(part, as)
		}
		if !errors.Is(err, fs.ErrExist) {
			return as, err
		}
	}
	return "", errors.New("Too many filename collisions in target directory")
}

// claim gives a file a name that is free, on a disk where no file has two. An empty file holds the name
// for the moment.
func (f *folder) claim(part, name string) error {
	held, err := f.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, onlyMine)
	if err != nil {
		if _, there := f.Lstat(name); there == nil {
			return fs.ErrExist
		}
		return err
	}
	held.Close()
	if err = f.move(part, name); err != nil {
		f.drop(name)
	}
	return err
}

// move gives a file a name, and takes it from the file that has it.
func (f *folder) move(part, name string) error {
	return disk.Retry(func() error { return f.Rename(part, name) })
}

func (f *folder) pathOf(name string) string { return filepath.Join(f.path, name) }

// part is a file that is being received.
type part struct {
	file *os.File
	sum  hash.Hash
	// size is how long it is now, and whole how long it has to get.
	size, whole int64
}

// failure is why a file was not saved, as the line at the end of its stream says it.
type failure struct{ code, text string }

func (f *failure) Error() string { return f.text }

// errGone is for a stream that the device gave up, or that its connection took along.
var errGone = errors.New("the stream is gone")

// take writes what comes until the device ends the stream. Its bytes are on their way to the disk before
// it may send more.
func (p *part) take(stream *lane.Stream) error {
	buffer := make([]byte, channel.BytesPerFrame)
	for {
		n, err := stream.Read(buffer)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return errGone
		}
		if p.size+int64(n) > p.whole {
			return &failure{"size_overflow", "Received more bytes than declared sizeBytes"}
		}
		if _, err := p.file.Write(buffer[:n]); err != nil {
			code := "io_error"
			if disk.IsFull(err) {
				code = "disk_full"
			}
			return &failure{code, why(err)}
		}
		p.sum.Write(buffer[:n])
		p.size += int64(n)
	}
}

func (p *part) digest() string { return hex.EncodeToString(p.sum.Sum(nil)) }

func newPart(file *os.File, whole int64) *part {
	return &part{file: file, sum: sha256.New(), whole: whole}
}

// say writes a line of JSON, as both sides of these streams do before and after the bytes.
func say(stream *lane.Stream, line any) error {
	_, err := stream.Write(append([]byte(js.Stringify(line)), '\n'))
	return err
}

// finish writes the last line.
func finish(stream *lane.Stream, line any) {
	if say(stream, line) == nil {
		stream.CloseWrite()
	}
}

// fail tells the device why its file was not saved, and ends what it may still send of it.
func fail(stream *lane.Stream, why *failure) {
	finish(stream, unsaved{Code: why.code, Message: why.text})
	code := "internal"
	if why.code == "size_overflow" {
		code = "invalid_params"
	}
	stream.Cancel(&rpc.Error{Code: code, Message: why.text})
}

// refused is the line that says why a file is not taken, and unsaved the one why it was not saved.
type refused struct {
	OK      bool   `json:"ok"`
	Code    string `json:"error"`
	Message string `json:"message"`
}

type unsaved struct {
	Done    bool   `json:"done"`
	Code    string `json:"error"`
	Message string `json:"message"`
}

// ready is the line that asks for the bytes, from where an earlier attempt ended.
type ready struct {
	OK   bool  `json:"ok"`
	From int64 `json:"resumeOffset"`
}

// why is an error as its stream says it.
func why(err error) string {
	if code := disk.Code(err); code != "" {
		return fmt.Sprintf("%s: %v", code, err)
	}
	return err.Error()
}
