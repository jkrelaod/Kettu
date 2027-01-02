// Package uploads keeps what a device sends ahead of a request that names it: each upload is a stream
// of bytes into a file, which is read once and removed. One that gets no bytes or is not named for a
// minute goes, and all do with the session. The bytes are written by whoever reads the connection, so
// a device that sends faster than the disk writes is read no faster than that.
package uploads

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/rpc"
	"github.com/kettuai/kettu/native/core/internal/remote/texts"
)

const (
	// mostBytes is as large as the agent host takes an attachment.
	mostBytes = 20 << 20
	// mostAtOnce is how many a device may have, over all its sessions.
	mostAtOnce = 8
	// idle is how long an upload may go without bytes, or unnamed.
	idle = time.Minute
)

// Folder holds the uploads of every device.
type Folder struct {
	path  string
	texts *texts.Texts

	mu    sync.Mutex
	count map[string]int
}

// Open makes the folder, without anything an earlier run left there.
func Open(path string, texts *texts.Texts) (*Folder, error) {
	if err := os.RemoveAll(path); err != nil {
		return nil, err
	}
	return &Folder{path: path, texts: texts, count: map[string]int{}}, os.MkdirAll(path, 0o700)
}

func (f *Folder) take(device string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.count[device] >= mostAtOnce {
		return false
	}
	f.count[device]++
	return true
}

func (f *Folder) release(device string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.count[device]--; f.count[device] == 0 {
		delete(f.count, device)
	}
}

// Uploads are those of one session.
type Uploads struct {
	folder *Folder
	device string
	// refused tells the device why the host gave one of its streams up.
	refused func(stream uint32, why *rpc.Error)

	mu      sync.Mutex
	closed  bool
	last    uint32
	uploads map[uint32]*Upload
}

// Upload is one that was not read yet.
type Upload struct {
	of     *Uploads
	stream uint32
	size   int64
	file   *os.File
	timer  *time.Timer
	// done is closed when all bytes are there, or the upload is gone; failed then says why.
	done chan struct{}

	received int64
	complete bool
	claimed  bool
	failed   *rpc.Error
}

// Of are the uploads of a new session of this device.
func (f *Folder) Of(device string, refused func(stream uint32, why *rpc.Error)) *Uploads {
	return &Uploads{folder: f, device: device, refused: refused, uploads: map[uint32]*Upload{}}
}

// Take reads the id of a stream that the device opens, for an upload or anything else. They are odd
// and grow; any other breaks the protocol.
func (u *Uploads) Take(id js.Value) (stream uint32, ok bool) {
	n, ok := id.SafeInteger()
	if !ok || n < 0 || n > math.MaxUint32 || n%2 == 0 {
		return 0, false
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if uint32(n) <= u.last {
		return 0, false
	}
	u.last = uint32(n)
	return u.last, true
}

// Open begins an upload of this size. ok is false when the stream's id breaks the protocol.
func (u *Uploads) Open(id, size js.Value) (ok bool) {
	stream, ok := u.Take(id)
	if !ok {
		return false
	}
	bytes, isSize := size.SafeInteger()
	switch {
	case !isSize || bytes < 0:
		u.refused(stream, broken("Upload %d has no size in bytes", stream))
	case bytes > mostBytes:
		u.refused(stream, u.folder.texts.Error("invalid_params", "remote.uploadTooLarge", "max", mostBytes))
	case !u.folder.take(u.device):
		u.refused(stream, u.folder.texts.Error("busy", "remote.uploadsBusy", "max", mostAtOnce))
	default:
		u.begin(stream, bytes)
	}
	return true
}

// broken is for what only a mistake or an attack does, so it is not translated.
func broken(format string, args ...any) *rpc.Error {
	return &rpc.Error{Code: "invalid_params", Message: fmt.Sprintf(format, args...)}
}

func (u *Uploads) begin(stream uint32, size int64) {
	name := make([]byte, 16)
	rand.Read(name)
	path := filepath.Join(u.folder.path, hex.EncodeToString(name)+".part")
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		u.folder.release(u.device)
		u.refused(stream, u.folder.texts.Error("internal", "remote.uploadUnwritable"))
		return
	}
	upload := &Upload{of: u, stream: stream, size: size, file: file, done: make(chan struct{})}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.uploads[stream] = upload
	upload.timer = time.AfterFunc(idle, upload.late)
	if u.closed {
		u.drop(upload, nil)
	}
}

// Bytes writes what came for an upload; any for one that is gone are left out.
func (u *Uploads) Bytes(stream uint32, data []byte) {
	u.mu.Lock()
	upload := u.uploads[stream]
	if upload == nil || upload.complete {
		u.mu.Unlock()
		return
	}
	upload.timer.Reset(idle)
	upload.received += int64(len(data))
	over := upload.received > upload.size
	u.mu.Unlock()
	if over {
		upload.fail(broken("Upload %d carried more than its %d bytes", stream, upload.size))
	} else if _, err := upload.file.Write(data); err != nil {
		upload.fail(u.folder.texts.Error("internal", "remote.uploadUnwritable"))
	}
}

// End is the device's word that an upload is whole.
func (u *Uploads) End(stream uint32) {
	u.mu.Lock()
	upload := u.uploads[stream]
	if upload == nil || upload.complete {
		u.mu.Unlock()
		return
	}
	upload.complete = upload.received == upload.size
	if upload.complete {
		upload.timer.Reset(idle)
		if upload.claimed {
			upload.timer.Stop()
		}
		close(upload.done)
	}
	u.mu.Unlock()
	if !upload.complete {
		upload.fail(broken("Upload %d ended after %d of its %d bytes", stream, upload.received, upload.size))
	}
}

// Cancel is the device giving an upload up. One that is being read already is not.
func (u *Uploads) Cancel(stream uint32) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if upload := u.uploads[stream]; upload != nil && !(upload.claimed && upload.complete) {
		u.drop(upload, broken("Upload %d was cancelled", stream))
	}
}

// Claim has the upload that a request names kept for it alone. Whoever has it must Release it.
func (u *Uploads) Claim(id js.Value) (*Upload, *rpc.Error) {
	stream, ok := id.SafeInteger()
	u.mu.Lock()
	defer u.mu.Unlock()
	upload := u.uploads[uint32(stream)]
	if !ok || stream < 0 || stream > math.MaxUint32 || upload == nil || upload.claimed {
		return nil, broken("Stream %s is no upload waiting on this connection", id)
	}
	upload.claimed = true
	if upload.timer.Reset(idle); upload.complete {
		upload.timer.Stop()
	}
	return upload, nil
}

// Here tells whether all of a claimed upload is there.
func (upload *Upload) Here() bool {
	select {
	case <-upload.done:
		return true
	default:
		return false
	}
}

// Read waits for the last byte, and is then the upload from its first.
func (upload *Upload) Read(ctx context.Context) (data io.Reader, size int64, failed *rpc.Error) {
	select {
	case <-upload.done:
	case <-ctx.Done():
		return nil, 0, upload.of.folder.texts.Error("invalid_params", "remote.connectionEnded")
	}
	upload.of.mu.Lock()
	failed = upload.failed
	upload.of.mu.Unlock()
	if failed != nil {
		return nil, 0, failed
	}
	return io.NewSectionReader(upload.file, 0, upload.size), upload.size, nil
}

// Release removes an upload that was read, or will not be.
func (upload *Upload) Release() {
	upload.of.mu.Lock()
	defer upload.of.mu.Unlock()
	upload.of.drop(upload, nil)
}

// DropUnfinished is for a connection that was lost with the bytes on their way. The device sends those
// uploads again; the whole ones wait for the requests that name them.
func (u *Uploads) DropUnfinished() {
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, upload := range u.uploads {
		if !upload.complete {
			u.drop(upload, u.folder.texts.Error("invalid_params", "remote.connectionEnded"))
		}
	}
}

// Close is for a session that is over.
func (u *Uploads) Close() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.closed = true
	for _, upload := range u.uploads {
		u.drop(upload, u.folder.texts.Error("invalid_params", "remote.connectionEnded"))
	}
}

// late is called when nothing happened with an upload for too long.
func (upload *Upload) late() {
	upload.of.mu.Lock()
	key := "remote.uploadStalled"
	if upload.complete {
		key = "remote.uploadUnclaimed"
	}
	upload.of.mu.Unlock()
	upload.fail(upload.of.folder.texts.Error("invalid_params", key, "seconds", int(idle.Seconds())))
}

// fail gives an upload up and tells the device, unless it is gone already.
func (upload *Upload) fail(why *rpc.Error) {
	upload.of.mu.Lock()
	dropped := upload.of.drop(upload, why)
	upload.of.mu.Unlock()
	if dropped {
		upload.of.refused(upload.stream, why)
	}
}

// drop forgets an upload, with why for a request that waits for it.
func (u *Uploads) drop(upload *Upload, why *rpc.Error) bool {
	if u.uploads[upload.stream] != upload {
		return false
	}
	delete(u.uploads, upload.stream)
	u.folder.release(u.device)
	upload.timer.Stop()
	if !upload.complete {
		upload.failed = why
		close(upload.done)
	}
	upload.file.Close()
	os.Remove(upload.file.Name())
	return true
}
