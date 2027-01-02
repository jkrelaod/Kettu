//go:build !windows

package disk

import "os"

// Open opens a file to read, which others may move or delete meanwhile.
func Open(name string) (*os.File, error) { return os.Open(name) }
