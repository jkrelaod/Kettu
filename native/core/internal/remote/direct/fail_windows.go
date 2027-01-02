package direct

import "golang.org/x/sys/windows"

const (
	errInUse      = windows.WSAEADDRINUSE
	errNotAllowed = windows.WSAEACCES
	errMissing    = windows.WSAEADDRNOTAVAIL
)
