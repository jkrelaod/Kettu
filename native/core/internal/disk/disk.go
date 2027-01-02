// Package disk writes files so that none is ever half written, on every system.
package disk

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// Replace writes a file through a new one beside it, and leaves it alone when nothing changes.
func Replace(name string, data []byte) error {
	if old, err := os.ReadFile(name); err == nil && bytes.Equal(old, data) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(name), 0o777); err != nil {
		return err
	}
	temporary := Beside(name)
	err := WriteNew(temporary, data)
	if err == nil {
		err = Rename(temporary, name)
	}
	if err != nil {
		os.Remove(temporary)
	}
	return err
}

// Beside is a name for a new file in the folder of another that no other writer takes.
func Beside(name string) string {
	random := make([]byte, 6)
	rand.Read(random)
	folder, base := filepath.Split(name)
	return filepath.Join(folder, fmt.Sprintf(".%s.%d.%s.tmp", base, os.Getpid(), hex.EncodeToString(random)))
}

// WriteNew makes a new file and waits until its bytes are on the disk.
func WriteNew(name string, data []byte) error {
	file, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
	if err != nil {
		return err
	}
	_, err = file.Write(data)
	if err == nil {
		err = file.Sync()
	}
	return errors.Join(err, file.Close())
}

// Rename moves a file or a folder. On Windows a scanner or indexer can hold a new one for a moment.
func Rename(from, to string) error {
	for attempt := 1; ; attempt++ {
		err := os.Rename(from, to)
		if err == nil || attempt > 4 || !isHeld(err) {
			return err
		}
		time.Sleep(time.Duration(attempt) * 50 * time.Millisecond)
	}
}

// IsFull tells whether the disk had no room for a file.
func IsFull(err error) bool {
	for _, full := range diskFull {
		if errors.Is(err, full) {
			return true
		}
	}
	return false
}
