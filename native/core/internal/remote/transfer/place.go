// Package transfer reads the files of this computer that its devices ask for, and writes those they
// send: one file, several as an archive, or one for the inbox.
package transfer

import (
	"cmp"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/kettuai/kettu/native/core/internal/disk"
	"github.com/kettuai/kettu/native/core/internal/js"
)

// Place is where a path that a device gave leads.
type Place struct {
	// Named is the path written out in full, and Real the one to read, whose links were followed when
	// it had to stay within a project.
	Named, Real string
}

var (
	// ErrPath is for what is no path, or one whose dots leave the project, and ErrOutside for one
	// whose links do.
	ErrPath    = errors.New("the path is none")
	ErrOutside = errors.New("the path leads out of the project")
	// ErrFolder is for a folder where a file is wanted, and ErrNoFile for what is neither.
	ErrFolder = errors.New("the path leads to a folder")
	ErrNoFile = errors.New("the path leads to no regular file")
)

// File is a file that a device reads.
type File struct {
	*os.File
	Name string
	Info fs.FileInfo
}

// Open opens the file at a path that Find reads. Any other error than those above and
// fs.ErrPermission says that it is not there.
func Open(path, project string) (*File, error) {
	place, err := Find(path, project)
	if err != nil {
		return nil, err
	}
	return open(place.Real, filepath.Base(place.Named))
}

// OpenGranted opens a file whose path was followed to its end before, unless a link is on that by now.
func OpenGranted(path string) (*File, error) {
	if real, err := realPath(path); err != nil || real != path {
		return nil, cmp.Or(err, ErrOutside)
	}
	return open(path, filepath.Base(path))
}

func open(path, name string) (*File, error) {
	// What is no file is not even opened, since that alone can wait for somebody at its other end.
	info, err := os.Stat(path)
	if err == nil {
		err = isFile(info)
	}
	if err != nil {
		return nil, err
	}
	file, err := disk.Open(path)
	if err != nil {
		return nil, err
	}
	if info, err = file.Stat(); err == nil {
		err = isFile(info)
	}
	if err != nil {
		file.Close()
		return nil, err
	}
	return &File{file, name, info}, nil
}

func isFile(info fs.FileInfo) error {
	switch {
	case info.IsDir():
		return ErrFolder
	case !info.Mode().IsRegular():
		return ErrNoFile
	}
	return nil
}

// Milliseconds is a time as devices read it, with what there is of finer parts.
func Milliseconds(at time.Time) float64 {
	return float64(at.Unix())*1000 + float64(at.Nanosecond())/1e6
}

// Find reads a path: one from the root or the home folder, or one within a project, which it may not
// leave. The error is fs.ErrNotExist when there is nothing within the project.
func Find(path, project string) (Place, error) {
	named, root, err := resolve(path, project)
	if err != nil || root == "" {
		return Place{named, named}, err
	}
	real, err := realPath(named)
	if err == nil {
		root, err = realPath(root)
	}
	switch {
	case errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR):
		return Place{}, fs.ErrNotExist
	case err != nil || !within(root, real):
		return Place{}, ErrOutside
	}
	return Place{named, real}, nil
}

// resolve writes a path out in full, and names the project's folder when it lies within.
func resolve(path, project string) (whole, root string, err error) {
	if path == "~" || strings.HasPrefix(path, "~/") || strings.HasPrefix(path, `~\`) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", "", ErrPath
		}
		path = home + string(filepath.Separator) + path[min(2, len(path)):]
	}
	if path == "" || strings.Contains(path, "\x00") {
		return "", "", ErrPath
	}
	if isWhole(path) {
		whole = filepath.Clean(path)
		if endsInSeparator(path) && !endsInSeparator(whole) {
			whole += string(filepath.Separator) // It asks for a folder, and a file is none.
		}
		return whole, "", nil
	}
	// On Windows, C:name lies in another folder.
	if !isProject(project) || filepath.VolumeName(path) != "" {
		return "", "", ErrPath
	}
	if root, err = filepath.Abs(project); err != nil {
		return "", "", ErrPath
	}
	whole = filepath.Join(root, path)
	if inside, err := filepath.Rel(root, whole); err != nil || !filepath.IsLocal(inside) {
		return "", "", ErrPath
	}
	return whole, root, nil
}

func isProject(path string) bool { return js.Trim(path) != "" && !strings.Contains(path, "\x00") }

// isWhole tells whether a path needs no other folder. On Windows, \name is from the root of the disk.
func isWhole(path string) bool {
	return filepath.IsAbs(path) || os.IsPathSeparator(path[0])
}

func endsInSeparator(path string) bool { return os.IsPathSeparator(path[len(path)-1]) }

// within tells whether a path without links is a folder or lies in it. The folders are compared and
// not their names, which can be written in more than one way.
func within(folder, path string) bool {
	wanted, err := os.Stat(folder)
	if err != nil {
		return false
	}
	for {
		if info, err := os.Stat(path); err == nil && os.SameFile(info, wanted) {
			return true
		}
		up := filepath.Dir(path)
		if up == path {
			return false
		}
		path = up
	}
}

// sameFolder tells whether two paths lead to one folder.
func sameFolder(a, b string) bool {
	first, err := os.Stat(a)
	if err != nil {
		return false
	}
	second, err := os.Stat(b)
	return err == nil && os.SameFile(first, second)
}
