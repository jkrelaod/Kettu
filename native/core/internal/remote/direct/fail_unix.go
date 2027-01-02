//go:build unix

package direct

import "syscall"

const (
	errInUse      = syscall.EADDRINUSE
	errNotAllowed = syscall.EACCES
	errMissing    = syscall.EADDRNOTAVAIL
)
