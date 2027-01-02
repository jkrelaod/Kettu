package transfer

import (
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/kettuai/kettu/native/core/internal/disk"
	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/rpc"
	"github.com/kettuai/kettu/native/core/internal/remote/texts"
)

const (
	mostEntries = 100_000
	deepest     = 64
)

// Archive is a ZIP of files and folders, which is made while it is read and holds no more of them than
// their names. Links in a folder are left out, since they could lead anywhere, or around in a circle.
type Archive struct {
	entries []entry
	// name is what it is called unless it was given a name.
	name string
	// names has the file behind each name.
	names map[string]string
	// limit is the size from which a file needs the longer fields.
	limit int64

	// at is how many entries were written, and listed how many of them the list at the end has.
	at, listed int
	ended      bool
	offset     int64
	list       int64
	long       bool
	file       *os.File
	// waiting is what was written, of which the first bytes were read.
	waiting []byte
	read    int
	failed  error
}

// entry is a file of the archive, or a folder with nothing in it, whose path is "".
type entry struct {
	name, path string
	changed    time.Time
	size       int64
	sum        uint32
	// offset is where the entry begins, and long whether its head has the longer fields.
	offset int64
	long   bool
}

// ArchiveError is why an archive cannot be made, and at which of its files.
type ArchiveError struct {
	// Code is that of the system, or one of the three below.
	Code, Name string
	text       string
	err        error
}

const (
	tooDeep = "DEPTH_LIMIT"
	tooMany = "ENTRY_LIMIT"
	grew    = "FILE_GREW"
)

func (e *ArchiveError) Error() string { return e.text }
func (e *ArchiveError) Unwrap() error { return e.err }

// For is the error as the device gets it.
func (e *ArchiveError) For(words *texts.Texts) *rpc.Error {
	failed := &rpc.Error{Code: "internal", Message: e.text, Data: js.Value(js.Stringify(struct {
		Name string `json:"archivePath"`
		Code string `json:"errno"`
	}{e.Name, e.Code}))}
	switch e.Code {
	case "EACCES", "EPERM":
		failed.Code = "forbidden"
	case tooDeep, tooMany:
		failed.Code = "invalid_params"
	case grew:
		failed.Message = words.Say("remote.archiveFileGrew")
	}
	return failed
}

// Grew tells whether an archive failed for a file that got too long while it was packed.
func Grew(err error) bool {
	failed, ok := errors.AsType[*ArchiveError](err)
	return ok && failed.Code == grew
}

func unreadable(what, name string, err error) error {
	code := cmp.Or(disk.Code(err), "EIO")
	return &ArchiveError{code, name, fmt.Sprintf(`Failed to %s "%s" (%s)`, what, name, code), err}
}

// Pack begins an archive of what lies at some places, leaving out what is not there.
func Pack(places []Place) (*Archive, error) {
	a := &Archive{names: map[string]string{}, limit: long32, name: "kettu-archive.zip"}
	choices := choose(places)
	if len(choices) == 1 {
		if only := filepath.Base(bare(choices[0].path)); isName(only) {
			a.name = only + ".zip"
		}
	}
	for _, chosen := range choices {
		if chosen.name == "" {
			continue
		}
		// One that was chosen itself may be a link.
		info, err := os.Stat(chosen.path)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			continue
		}
		if err != nil {
			return nil, unreadable("inspect", chosen.name, err)
		}
		if err := a.add(chosen.path, chosen.name, info, 0); err != nil {
			return nil, err
		}
	}
	a.names = nil
	return a, nil
}

// choice is what was chosen, and its name in the archive.
type choice struct{ path, name string }

// choose names what was chosen: by its own name what lies in one folder, and the rest from the folder
// that all lie in, so that two of one name stay apart. On Windows they can lie on more than one disk.
func choose(places []Place) []choice {
	type item struct {
		path, named, disk string
		folders, parts    []string
	}
	var items []item
	seen := map[string]bool{}
	// shared are the folders that all on a disk lie in.
	shared := map[string][]string{}
	for _, place := range places {
		named := bare(place.Named)
		if at := key(named + "\x00" + bare(place.Real)); seen[at] {
			continue
		} else {
			seen[at] = true
		}
		disk := filepath.VolumeName(named)
		i := item{place.Real, named, disk, parts(filepath.Dir(named)[len(disk):]), parts(named[len(disk):])}
		items = append(items, i)
		if others, met := shared[key(disk)]; met {
			shared[key(disk)] = common(others, i.folders)
		} else {
			shared[key(disk)] = i.folders
		}
	}
	choices := make([]choice, len(items))
	for n, i := range items {
		var name string
		if len(items) > 1 {
			name = plain(strings.Join(i.parts[len(shared[key(i.disk)]):], "/"))
		}
		name = cmp.Or(name, plain(filepath.Base(i.named)), plain(filepath.Base(i.path)))
		if len(shared) > 1 {
			name = plain(cmp.Or(plain(strings.ReplaceAll(i.disk, ":", "")), "root") + "/" + name)
		}
		choices[n] = choice{i.path, name}
	}
	return choices
}

// key is a path as the system compares it.
func key(path string) string {
	if runtime.GOOS == "windows" {
		return strings.ToLower(path)
	}
	return path
}

// common is what both begin with.
func common(a, b []string) []string {
	for n := range a {
		if n == len(b) || key(a[n]) != key(b[n]) {
			return a[:n]
		}
	}
	return a
}

// bare is a path without a separator at its end.
func bare(path string) string {
	path = filepath.Clean(path)
	if short := strings.TrimRight(path, `/\`); len(short) > len(filepath.VolumeName(path)) {
		return short
	}
	return path
}

func parts(path string) []string {
	return strings.FieldsFunc(path, func(r rune) bool { return r == '/' || r == '\\' })
}

// plain is a path as the archive has it, which leads to nothing outside.
func plain(path string) string {
	return strings.ToValidUTF8(strings.Join(slices.DeleteFunc(parts(path), func(part string) bool {
		return part == "." || part == ".."
	}), "/"), "\ufffd")
}

// Len is how many entries the archive has.
func (a *Archive) Len() int { return len(a.entries) }

// add takes a file, or a folder with all in it.
func (a *Archive) add(path, name string, info fs.FileInfo, depth int) error {
	switch {
	case info.Mode().IsRegular():
		return a.enter(path, entry{name: name, path: path, changed: info.ModTime(), size: info.Size()})
	case !info.IsDir():
		return nil
	}
	folder, err := os.Open(path)
	if err != nil {
		return unreadable("read directory", name, err)
	}
	inside, err := folder.ReadDir(-1)
	folder.Close()
	if err != nil {
		return unreadable("read directory", name, err)
	}
	if len(inside) == 0 {
		return a.enter(path, entry{name: name + "/", changed: info.ModTime()})
	}
	slices.SortFunc(inside, func(a, b fs.DirEntry) int { return js.Compare(a.Name(), b.Name()) })
	for _, item := range inside {
		if item.Type()&fs.ModeSymlink != 0 {
			continue
		}
		name := plain(name + "/" + item.Name())
		if depth == deepest {
			return &ArchiveError{tooDeep, name, fmt.Sprintf(`Archive directory depth exceeds limit (%d) at "%s"`, deepest, name), nil}
		}
		path := filepath.Join(path, item.Name())
		info, err := item.Info()
		if err == nil && info.Mode()&fs.ModeIrregular != 0 {
			// On Windows that is a junction, or a file that is fetched once it is read.
			if _, err := os.Readlink(path); err == nil {
				continue
			}
			info, err = os.Stat(path)
		}
		if err != nil {
			return unreadable("inspect", name, err)
		}
		if err := a.add(path, name, info, depth+1); err != nil {
			return err
		}
	}
	return nil
}

// enter gives a file its name in the archive, unless the file was chosen twice. Another file that has
// the name already gets its name with a number.
func (a *Archive) enter(path string, e entry) error {
	path = key(filepath.Clean(path))
	if other, taken := a.names[e.name]; taken {
		if other == path {
			return nil
		}
		e.name = a.free(e.name)
	}
	if len(a.entries) == mostEntries {
		return &ArchiveError{tooMany, e.name, fmt.Sprintf("Archive exceeds maximum entry limit (%d)", mostEntries), nil}
	}
	a.names[e.name] = path
	a.entries = append(a.entries, e)
	return nil
}

func (a *Archive) free(name string) string {
	stem, ending := name, ""
	if folder, ok := strings.CutSuffix(name, "/"); ok {
		stem, ending = folder, "/"
	} else if dot, slash := strings.LastIndexByte(name, '.'), strings.LastIndexByte(name, '/'); dot > slash+1 {
		stem, ending = name[:dot], name[dot:]
	}
	for n := 2; ; n++ {
		free := fmt.Sprintf("%s (%d)%s", stem, n, ending)
		if _, taken := a.names[free]; !taken {
			return free
		}
	}
}

// Read gives the next bytes of the archive, as many as there is room for.
func (a *Archive) Read(into []byte) (n int, err error) {
	for n < len(into) && a.failed == nil {
		var read int
		switch {
		case a.read < len(a.waiting):
			read = copy(into[n:], a.waiting[a.read:])
			a.read += read
		case a.file != nil:
			read, a.failed = a.pack(into[n:])
		case a.at < len(a.entries):
			a.failed = a.begin(&a.entries[a.at])
		case a.listed < len(a.entries):
			a.enlist(&a.entries[a.listed])
			a.listed++
		case !a.ended:
			a.end()
			a.ended = true
		default:
			a.failed = io.EOF
		}
		n += read
	}
	if n > 0 {
		return n, nil
	}
	return 0, a.failed
}

// Close is for an archive that is not read to its end too.
func (a *Archive) Close() error {
	if a.file == nil {
		return nil
	}
	file := a.file
	a.file = nil
	a.failed = cmp.Or(a.failed, error(fs.ErrClosed))
	return file.Close()
}

func (a *Archive) begin(e *entry) error {
	e.offset = a.offset
	e.long = e.size >= a.limit
	e.size = 0
	if e.path == "" {
		a.head(e)
		a.packed()
		return nil
	}
	file, err := disk.Open(e.path)
	if err != nil {
		return unreadable("read file", e.name, err)
	}
	a.file = file
	a.head(e)
	return nil
}

// packed goes on to the next entry, or to the list of them all.
func (a *Archive) packed() {
	if a.at++; a.at == len(a.entries) {
		a.list = a.offset
	}
}

// pack reads on in the file of the entry that is written.
func (a *Archive) pack(into []byte) (int, error) {
	e := &a.entries[a.at]
	n, err := a.file.Read(into)
	if err != nil && err != io.EOF {
		return 0, unreadable("read file", e.name, err)
	}
	if e.size += int64(n); !e.long && e.size >= a.limit {
		return 0, &ArchiveError{grew, e.name, "A file got too long while it was packed", nil}
	}
	e.sum = crc32.Update(e.sum, crc32.IEEETable, into[:n])
	a.offset += int64(n)
	if err == io.EOF {
		a.file.Close()
		a.file = nil
		a.sizes(e)
		a.packed()
	}
	return n, nil
}

// What the format's numbers mean, as APPNOTE.TXT of PKWARE has it.
const (
	long32 = 1<<32 - 1
	long16 = 1<<16 - 1

	version   = 20 // What the plain fields need,
	version64 = 45 // and the longer.
	isUTF8    = 1 << 11
	sizesCome = 1 << 3 // The sizes come behind the file.
	longID    = 1      // The longer fields, in an entry's extra ones.
	isFolder  = 0x10
)

// record is a part of the format as it is written.
type record []byte

func (r record) shorts(numbers ...uint16) record {
	for _, n := range numbers {
		r = binary.LittleEndian.AppendUint16(r, n)
	}
	return r
}

func (r record) ints(numbers ...uint32) record {
	for _, n := range numbers {
		r = binary.LittleEndian.AppendUint32(r, n)
	}
	return r
}

func (r record) longs(numbers ...int64) record {
	for _, n := range numbers {
		r = binary.LittleEndian.AppendUint64(r, uint64(n))
	}
	return r
}

// write has the next record read after those before it.
func (a *Archive) write(r record) {
	a.offset += int64(len(r))
	a.waiting, a.read = r, 0
}

// blank is the memory for the next record, once all before it was read.
func (a *Archive) blank() record { return a.waiting[:0] }

// head writes what stands before a file.
func (a *Archive) head(e *entry) {
	needs, flags := e.kind()
	size, extra := uint32(0), record(nil)
	if e.long {
		// Sizes at their limit send the reader to the longer fields. Those are 0 here, and say how long
		// the numbers behind the file are.
		size, extra = long32, record(nil).shorts(longID, 16).longs(0, 0)
	}
	clock, day := stamp(e.changed)
	r := a.blank().ints(0x04034b50).shorts(needs, flags, 0, clock, day).ints(0, size, size)
	r = r.shorts(uint16(len(e.name)), uint16(len(extra)))
	a.write(append(append(r, e.name...), extra...))
}

// sizes writes what stands behind a file.
func (a *Archive) sizes(e *entry) {
	r := a.blank().ints(0x08074b50, e.sum)
	if e.long {
		r = r.longs(e.size, e.size)
	} else {
		r = r.ints(uint32(e.size), uint32(e.size))
	}
	a.write(r)
}

// enlist writes what the list at the end has of a file.
func (a *Archive) enlist(e *entry) {
	needs, flags := e.kind()
	var numbers []int64
	if e.size >= long32 {
		numbers = append(numbers, e.size, e.size)
	}
	if e.offset >= long32 {
		numbers = append(numbers, e.offset)
	}
	var extra record
	if numbers != nil {
		a.long, needs = true, version64
		extra = extra.shorts(longID, uint16(8*len(numbers))).longs(numbers...)
	}
	attributes := uint32(0)
	if e.path == "" {
		attributes = isFolder
	}
	size, offset := uint32(min(e.size, long32)), uint32(min(e.offset, long32))
	clock, day := stamp(e.changed)
	r := a.blank().ints(0x02014b50).shorts(needs, needs, flags, 0, clock, day).ints(e.sum, size, size)
	r = r.shorts(uint16(len(e.name)), uint16(len(extra)), 0, 0, 0).ints(attributes, offset)
	a.write(append(append(r, e.name...), extra...))
}

// kind is which version of the format an entry needs, and its flags.
func (e *entry) kind() (needs, flags uint16) {
	needs, flags = version, isUTF8|sizesCome
	if e.long {
		needs = version64
	}
	if e.path == "" {
		flags = isUTF8
	}
	return needs, flags
}

// end writes what stands behind the list, where a reader begins.
func (a *Archive) end() {
	count, start, size := int64(len(a.entries)), a.list, a.offset-a.list
	r := a.blank()
	if a.long || count >= long16 || start >= long32 || size >= long32 {
		r = r.ints(0x06064b50).longs(44).shorts(version64, version64).ints(0, 0).longs(count, count, size, start)
		r = r.ints(0x07064b50, 0).longs(a.offset).ints(1)
	}
	few := uint16(min(count, long16))
	r = r.ints(0x06054b50).shorts(0, 0, few, few).ints(uint32(min(size, long32)), uint32(min(start, long32)))
	a.write(r.shorts(0))
}

// stamp is a time as the format has it: this computer's clock, in steps of two seconds.
func stamp(at time.Time) (clock, day uint16) {
	at = at.Local()
	year := max(1980, min(at.Year(), 2107))
	return uint16(at.Hour()<<11 | at.Minute()<<5 | at.Second()/2),
		uint16((year-1980)<<9 | int(at.Month())<<5 | at.Day())
}
