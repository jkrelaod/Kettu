package disk

import (
	"syscall"

	"golang.org/x/sys/windows"
)

// codes are the names Unix has for what Windows says.
var codes = map[syscall.Errno]string{
	windows.ERROR_FILE_NOT_FOUND:          "ENOENT",
	windows.ERROR_PATH_NOT_FOUND:          "ENOENT",
	windows.ERROR_INVALID_NAME:            "ENOENT",
	windows.ERROR_INVALID_DRIVE:           "ENOENT",
	windows.ERROR_BAD_NETPATH:             "ENOENT",
	windows.ERROR_BAD_NET_NAME:            "ENOENT",
	windows.ERROR_DIRECTORY:               "ENOTDIR",
	windows.ERROR_ACCESS_DENIED:           "EPERM",
	windows.ERROR_PRIVILEGE_NOT_HELD:      "EPERM",
	windows.ERROR_SHARING_VIOLATION:       "EBUSY",
	windows.ERROR_LOCK_VIOLATION:          "EBUSY",
	windows.ERROR_FILE_EXISTS:             "EEXIST",
	windows.ERROR_ALREADY_EXISTS:          "EEXIST",
	windows.ERROR_DIR_NOT_EMPTY:           "ENOTEMPTY",
	windows.ERROR_DISK_FULL:               "ENOSPC",
	windows.ERROR_HANDLE_DISK_FULL:        "ENOSPC",
	windows.ERROR_NOT_SAME_DEVICE:         "EXDEV",
	windows.ERROR_NOT_SUPPORTED:           "ENOTSUP",
	windows.ERROR_WRITE_PROTECT:           "EROFS",
	windows.ERROR_TOO_MANY_OPEN_FILES:     "EMFILE",
	windows.ERROR_FILENAME_EXCED_RANGE:    "ENAMETOOLONG",
	windows.ERROR_CANT_RESOLVE_FILENAME:   "ELOOP",
	windows.ERROR_INVALID_PARAMETER:       "EINVAL",
	windows.ERROR_NOT_READY:               "EIO",
	windows.ERROR_CRC:                     "EIO",
	windows.ERROR_GEN_FAILURE:             "EIO",
	windows.ERROR_CLOUD_FILE_NOT_IN_SYNC:  "EIO",
	windows.ERROR_CLOUD_FILE_UNSUCCESSFUL: "EIO",

	windows.WSAECONNREFUSED:           "ECONNREFUSED",
	windows.ERROR_CONNECTION_REFUSED:  "ECONNREFUSED",
	windows.WSAECONNRESET:             "ECONNRESET",
	windows.ERROR_NETNAME_DELETED:     "ECONNRESET",
	windows.WSAECONNABORTED:           "ECONNABORTED",
	windows.ERROR_CONNECTION_ABORTED:  "ECONNABORTED",
	windows.WSAETIMEDOUT:              "ETIMEDOUT",
	windows.ERROR_SEM_TIMEOUT:         "ETIMEDOUT",
	windows.WSAENETUNREACH:            "ENETUNREACH",
	windows.ERROR_NETWORK_UNREACHABLE: "ENETUNREACH",
	windows.WSAEHOSTUNREACH:           "EHOSTUNREACH",
	windows.ERROR_HOST_UNREACHABLE:    "EHOSTUNREACH",
	windows.WSAEADDRNOTAVAIL:          "EADDRNOTAVAIL",
	windows.WSAEADDRINUSE:             "EADDRINUSE",
	windows.WSAEACCES:                 "EACCES",
	windows.WSAESHUTDOWN:              "EPIPE",
	windows.ERROR_BROKEN_PIPE:         "EPIPE",
	windows.ERROR_NO_DATA:             "EPIPE",
}

func codeOf(errno syscall.Errno) string {
	if name := codes[errno]; name != "" {
		return name
	}
	for name, known := range map[string]syscall.Errno{
		"ENOENT": syscall.ENOENT, "ENOTDIR": syscall.ENOTDIR, "EISDIR": syscall.EISDIR, "ELOOP": syscall.ELOOP,
		"EEXIST": syscall.EEXIST, "EINVAL": syscall.EINVAL, "EACCES": syscall.EACCES, "EPERM": syscall.EPERM,
	} {
		if errno == known {
			return name
		}
	}
	return ""
}
