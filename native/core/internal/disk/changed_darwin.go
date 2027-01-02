package disk

import (
	"os"
	"syscall"
	"time"
)

// ChangedAt is when anything of an open file changed last, its name and rights included.
func ChangedAt(file *os.File) time.Time {
	var info syscall.Stat_t
	if syscall.Fstat(int(file.Fd()), &info) != nil {
		return time.Time{}
	}
	return time.Unix(info.Ctimespec.Unix())
}
