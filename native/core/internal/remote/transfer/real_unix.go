//go:build !windows

package transfer

import "path/filepath"

// realPath follows every link in a path, without opening what it leads to.
func realPath(path string) (string, error) { return filepath.EvalSymlinks(path) }
