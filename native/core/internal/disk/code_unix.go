//go:build !windows

package disk

import (
	"syscall"

	"golang.org/x/sys/unix"
)

func codeOf(errno syscall.Errno) string { return unix.ErrnoName(errno) }
