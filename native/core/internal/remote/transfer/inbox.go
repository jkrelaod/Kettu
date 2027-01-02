package transfer

import (
	"cmp"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/devices"
	"github.com/kettuai/kettu/native/core/internal/remote/lane"
	"github.com/kettuai/kettu/native/core/internal/remote/rpc"
)

const (
	// mostSending is how many files a device sends to the inbox at once.
	mostSending = 8
	// mostRecent is how many of the files the inbox got are known.
	mostRecent = 10
	// longestNote is how long the note beside an unfinished file may be.
	longestNote = 16 << 10
	longestType = 128
)

var (
	offerID  = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)
	mimeType = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9!#$&^_.+-]{0,63}/[a-zA-Z0-9][a-zA-Z0-9!#$&^_.+-]{0,63}$`)
)

// Received is a file the inbox got.
type Received struct {
	ID       string `json:"transferId"`
	Name     string `json:"filename"`
	Path     string `json:"savedPath"`
	Size     int64  `json:"sizeBytes"`
	Device   string `json:"deviceId"`
	From     string `json:"deviceName"`
	At       int64  `json:"receivedAt"`
	Verified bool   `json:"sha256Verified"`
}

// note is what lies beside an unfinished file, so that the device that sent it can go on with it.
type note struct {
	Version int    `json:"version"`
	ID      string `json:"transferId"`
	Name    string `json:"filename"`
	Size    int64  `json:"sizeBytes"`
	Sum     string `json:"sha256"`
	Device  string `json:"deviceId"`
	At      int64  `json:"updatedAt"`
}

// Recent are the files the inbox got last, the newest first.
func (s *Service) Recent() []Received {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.recent)
}

// Active is how many files the inbox is getting.
func (s *Service) Active() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.active)
}

// Drop answers a stream that sends a file to the inbox. A file that was sent in part stays there without
// its name, and the device sends the rest another time.
func (s *Service) Drop(asked *lane.Incoming, device devices.Device) {
	s.mu.Lock()
	if s.sending[device.ID] >= mostSending {
		s.mu.Unlock()
		asked.Reject(&rpc.Error{Code: "busy", Message: fmt.Sprintf("Device exceeded maximum concurrent inbox transfers (%d)", mostSending)})
		return
	}
	if s.sending == nil {
		s.sending, s.active = map[string]int{}, map[string]bool{}
	}
	s.sending[device.ID]++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.sending[device.ID]--; s.sending[device.ID] == 0 {
			delete(s.sending, device.ID)
		}
	}()

	stream := asked.Accept()
	offer, failed := offerOf(asked.Meta)
	if failed != nil {
		finish(stream, *failed)
		return
	}
	settings := s.Inbox()
	folder, err := openFolder(settings.Path())
	if err != nil {
		finish(stream, refused{Code: "io_error", Message: why(err)})
		return
	}
	defer folder.Close()
	at := folder.path + "\x00" + offer.ID
	s.mu.Lock()
	busy := s.active[at]
	s.active[at] = true
	s.mu.Unlock()
	if busy {
		finish(stream, refused{Code: "busy", Message: "Transfer " + offer.ID + " is already in progress"})
		return
	}
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.active, at)
	}()
	d := &drop{Service: s, stream: stream, folder: folder, offer: offer, device: device,
		name: unfinished + offer.ID + ".part", note: unfinished + offer.ID + ".part.json"}
	d.receive(settings)
}

// drop is a file on its way to the inbox.
type drop struct {
	*Service
	stream *lane.Stream
	folder *folder
	offer  Offer
	device devices.Device
	// name is that of the unfinished file, and note that of what is noted of it.
	name, note string
}

func (d *drop) receive(settings Inbox) {
	from, err := d.begun()
	if err != nil {
		finish(d.stream, refused{Code: "io_error", Message: why(err)})
		return
	}
	left := uint64(d.offer.Size - from)
	if free := d.free(d.folder.path); free < left || free-left < uint64(settings.Spare) {
		finish(d.stream, refused{Code: "disk_full", Message: "Insufficient disk space headroom in inbox directory"})
		return
	}
	if settings.Ask && !d.allowed(d.stream, d.offer, d.device) {
		return
	}
	part, err := d.open(from)
	if err != nil {
		finish(d.stream, refused{Code: "io_error", Message: why(err)})
		return
	}
	defer part.file.Close()
	if err = say(d.stream, ready{true, from}); err == nil {
		err = part.take(d.stream)
	}
	part.file.Close()
	failed, told := errors.AsType[*failure](err)
	switch {
	case told:
		if failed.code == "size_overflow" {
			d.folder.drop(d.name, d.note) // What came is not what was offered.
		}
		fail(d.stream, failed)
		return
	case err != nil:
		d.Log("info", fmt.Sprintf("Inbox transfer %s interrupted at %d/%d bytes; partial file kept for resume", d.offer.ID, part.size, part.whole))
		return
	case part.size != part.whole:
		finish(d.stream, unsaved{Code: "size_mismatch", Message: fmt.Sprintf("Expected %d bytes, received %d", part.whole, part.size)})
		return
	case part.digest() != d.offer.Sum:
		d.folder.drop(d.name, d.note)
		finish(d.stream, unsaved{Code: "hash_mismatch", Message: "SHA-256 verification failed for received inbox file"})
		return
	}
	name, err := d.folder.place(d.name, d.offer.Name)
	if err != nil {
		finish(d.stream, unsaved{Code: "io_error", Message: why(err)})
		return
	}
	d.folder.drop(d.note)
	d.got(name)
	finish(d.stream, struct {
		Done bool   `json:"done"`
		Name string `json:"savedName"`
		Size int64  `json:"bytesWritten"`
		Sum  string `json:"sha256"`
	}{true, name, part.size, d.offer.Sum})
}

// begun is how much of the file an earlier attempt of the same device left. Nothing in the inbox that has
// the names of the unfinished file may be a link, which could lead to any other file.
func (d *drop) begun() (size int64, err error) {
	var sizes [2]int64
	whole := true
	for i, name := range []string{d.name, d.note} {
		info, err := d.folder.Lstat(name)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			whole = false
		case err != nil:
			return 0, err
		case info.Mode()&fs.ModeSymlink != 0:
			return 0, errors.New("Refusing to follow symbolic link inside inbox")
		default:
			whole = whole && info.Mode().IsRegular()
			sizes[i] = info.Size()
		}
	}
	if !whole || sizes[0] > d.offer.Size || sizes[1] > longestNote {
		return 0, nil
	}
	text, err := d.folder.ReadFile(d.note)
	var n note
	if err != nil || json.Unmarshal(text, &n, js.Lenient) != nil || n.Version != 1 || n.ID != d.offer.ID ||
		n.Size != d.offer.Size || n.Sum != d.offer.Sum || n.Device != d.device.ID {
		return 0, nil
	}
	return sizes[0], nil
}

// open opens the unfinished file where the rest of it goes, and has read what is there for its sum.
func (d *drop) open(from int64) (*part, error) {
	if from == 0 {
		return d.start()
	}
	file, err := d.folder.OpenFile(d.name, os.O_RDWR, onlyMine)
	if err != nil {
		return nil, err
	}
	part := newPart(file, d.offer.Size)
	if _, err = io.CopyN(part.sum, file, from); err == nil {
		err = file.Truncate(from)
	}
	if err != nil {
		file.Close()
		d.folder.drop(d.name, d.note)
		return nil, err
	}
	part.size = from
	return part, nil
}

// start begins the file anew, with the note beside it.
func (d *drop) start() (*part, error) {
	d.folder.drop(d.name, d.note)
	about, err := d.folder.OpenFile(d.note, os.O_WRONLY|os.O_CREATE|os.O_EXCL, onlyMine)
	if err != nil {
		return nil, err
	}
	_, err = about.WriteString(js.Stringify(note{
		1, d.offer.ID, d.offer.Name, d.offer.Size, d.offer.Sum, d.device.ID, time.Now().UnixMilli(),
	}) + "\n")
	if err = cmp.Or(err, about.Close()); err != nil {
		return nil, err
	}
	file, err := d.folder.OpenFile(d.name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, onlyMine)
	if err != nil {
		return nil, err
	}
	return newPart(file, d.offer.Size), nil
}

// got notes a file that the inbox has now, and tells whoever shows it.
func (d *drop) got(name string) {
	item := Received{
		ID: d.offer.ID, Name: name, Path: d.folder.pathOf(name), Size: d.offer.Size,
		Device: d.device.ID, From: cmp.Or(d.device.Name, d.device.ID), At: time.Now().UnixMilli(), Verified: true,
	}
	d.mu.Lock()
	d.recent = slices.Insert(d.recent, 0, item)
	d.recent = d.recent[:min(len(d.recent), mostRecent)]
	d.mu.Unlock()
	if d.Received != nil {
		d.Received(item)
	}
}

// offerOf reads what a device offers, or why that is no file it may send.
func offerOf(asked js.Object) (offer Offer, failed *refused) {
	no := func(code, message string) (Offer, *refused) {
		return Offer{}, &refused{Code: code, Message: message}
	}
	offer = Offer{ID: text(asked["transferId"]), Name: text(asked["filename"]), Size: count(asked["sizeBytes"]),
		Sum: strings.ToLower(text(asked["sha256"])), Type: text(asked["mimeType"])}
	switch {
	case asked == nil:
		return no("invalid_offer", "Inbox offer metadata must be an object")
	case !offerID.MatchString(offer.ID) || strings.Contains(offer.ID, ".."):
		return no("invalid_offer", "Inbox offer has an invalid transferId")
	case !isName(offer.Name):
		return no("invalid_filename", "Inbox offer filename is invalid or unsafe")
	case offer.Size < 0:
		return no("invalid_offer", "Inbox offer sizeBytes must be a non-negative safe integer")
	case !isSum(offer.Sum):
		return no("invalid_offer", "Inbox offer sha256 must be a 64-character hex digest")
	case asked.Has("mimeType") && (len(offer.Type) > longestType || !mimeType.MatchString(offer.Type)):
		return no("invalid_offer", "Inbox offer mimeType is invalid")
	}
	return offer, nil
}
