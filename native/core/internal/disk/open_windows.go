package disk

import (
	"os"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Open opens a file to read, which others may move or delete meanwhile.
func Open(name string) (*os.File, error) {
	failed := func(err error) (*os.File, error) { return nil, &os.PathError{Op: "open", Path: name, Err: err} }
	path, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return failed(err)
	}
	file, err := windows.CreateFile(path, windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return failed(err)
	}
	return os.NewFile(uintptr(file), name), nil
}

// ChangedAt is when anything of an open file changed last, its name and rights included.
func ChangedAt(file *os.File) time.Time {
	var info struct {
		created, read, written, changed windows.Filetime
		attributes, _                   uint32
	}
	if windows.GetFileInformationByHandleEx(windows.Handle(file.Fd()), windows.FileBasicInfo,
		(*byte)(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))) != nil {
		return time.Time{}
	}
	return time.Unix(0, info.changed.Nanoseconds())
}
