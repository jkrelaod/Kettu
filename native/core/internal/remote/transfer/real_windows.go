package transfer

import "github.com/kettuai/kettu/native/core/internal/files/watch"

// realPath follows every link and junction in a path, without reading what it leads to.
func realPath(path string) (string, error) { return watch.RealPath(path) }
