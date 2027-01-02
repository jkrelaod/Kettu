package transfer

import (
	"cmp"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"regexp"
	"strings"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/channel"
	"github.com/kettuai/kettu/native/core/internal/remote/devices"
	"github.com/kettuai/kettu/native/core/internal/remote/lane"
	"github.com/kettuai/kettu/native/core/internal/remote/rpc"
	"github.com/kettuai/kettu/native/core/internal/remote/texts"
)

// mostPaths is how many files and folders one archive is asked for with.
const mostPaths = 200

// Files answers a stream that reads files of this computer or writes one.
func (s *Service) Files(asked *lane.Incoming, device devices.Device) {
	switch op, named := asked.Meta["op"].String(); {
	case !named:
		asked.Reject(invalid("file-transfer meta.op is required"))
	case op == "pull-file":
		s.send(asked)
	case op == "pull-archive":
		s.sendArchive(asked)
	case op == "push-file":
		s.receive(asked, device)
	default:
		asked.Reject(invalid("Unsupported file-transfer op: " + op))
	}
}

// send sends a file, or a part of it.
func (s *Service) send(asked *lane.Incoming) {
	file, err := Open(text(asked.Meta["path"]), text(asked.Meta["projectPath"]))
	if err != nil {
		asked.Reject(unopened(err))
		return
	}
	defer file.Close()
	size, offset := file.Info.Size(), max(0, count(asked.Meta["offset"]))
	if offset > size {
		asked.Reject(invalid("offset exceeds file size"))
		return
	}
	length := size - offset
	if wanted := count(asked.Meta["length"]); wanted >= 0 {
		length = min(length, wanted)
	}
	stream := asked.Accept()
	if say(stream, struct {
		OK      bool    `json:"ok"`
		Name    string  `json:"filename"`
		Size    int64   `json:"sizeBytes"`
		Offset  int64   `json:"offset"`
		Length  int64   `json:"length"`
		Changed float64 `json:"mtimeMs"`
	}{true, file.Name, size, offset, length, Milliseconds(file.Info.ModTime())}) != nil {
		return
	}
	sent, err := pour(stream, io.NewSectionReader(file, offset, length))
	if err == nil && sent < length {
		err = fmt.Errorf("File ended early while reading (sent %d of %d bytes)", sent, length)
	}
	s.end(stream, err)
}

// unopened is why a file is not sent.
func unopened(err error) *rpc.Error {
	switch {
	case errors.Is(err, ErrPath):
		return invalid("Invalid file path")
	case errors.Is(err, ErrOutside):
		return invalid("File path escapes project root")
	case errors.Is(err, ErrFolder):
		folder := invalid("Target path is a directory")
		folder.Data = js.Value(`{"reason":"is_directory"}`)
		return folder
	case errors.Is(err, ErrNoFile):
		return invalid("Target path is not a regular file")
	case errors.Is(err, fs.ErrPermission):
		return &rpc.Error{Code: "forbidden", Message: "Unable to open file for reading"}
	}
	return &rpc.Error{Code: "not_found", Message: "File not found"}
}

// end ends a stream that was written to, as it should or with why not.
func (s *Service) end(stream *lane.Stream, err error) {
	failed, isArchive := errors.AsType[*ArchiveError](err)
	switch {
	case err == nil:
		stream.CloseWrite()
	case errors.Is(err, errGone):
	case isArchive:
		stream.Cancel(failed.For(s.Texts))
	default:
		stream.Cancel(&rpc.Error{Code: "internal", Message: why(err)})
	}
}

// pour writes all there is to read, in parts that each fill a frame.
func pour(stream *lane.Stream, from io.Reader) (sent int64, err error) {
	buffer := make([]byte, channel.BytesPerFrame)
	for {
		n, err := io.ReadFull(from, buffer)
		if n > 0 {
			if _, err := stream.Write(buffer[:n]); err != nil {
				return sent, errGone
			}
			sent += int64(n)
		}
		switch {
		case err == io.EOF || err == io.ErrUnexpectedEOF:
			return sent, nil
		case err != nil:
			return sent, err
		}
	}
}

// sendArchive sends files and folders as one archive.
func (s *Service) sendArchive(asked *lane.Incoming) {
	archive, name, failed := Requested(asked.Meta, s.Texts)
	if failed == nil && archive.Len() == 0 {
		failed = &rpc.Error{Code: "not_found", Message: "No readable files found for archive"}
	}
	if failed != nil {
		asked.Reject(failed)
		return
	}
	defer archive.Close()
	stream := asked.Accept()
	if say(stream, struct {
		OK    bool   `json:"ok"`
		Name  string `json:"archiveName"`
		Count int    `json:"entryCount"`
	}{true, name, archive.Len()}) == nil {
		_, err := pour(stream, archive)
		s.end(stream, err)
	}
}

// Requested begins the archive that a device asked for, and names it.
func Requested(asked js.Object, words *texts.Texts) (*Archive, string, *rpc.Error) {
	paths := asked["paths"].Array()
	if len(paths) == 0 || len(paths) > mostPaths {
		return nil, "", invalid("paths must be a non-empty array")
	}
	var places []Place
	for _, value := range paths {
		path, ok := value.String()
		if !ok {
			return nil, "", invalid("Every path must be a string")
		}
		place, err := Find(path, text(asked["projectPath"]))
		switch {
		case errors.Is(err, ErrPath):
			return nil, "", invalid("Invalid path: " + path)
		case errors.Is(err, ErrOutside):
			return nil, "", invalid("Path escapes project root: " + path)
		case err == nil:
			places = append(places, place)
		}
	}
	archive, err := Pack(places)
	if failed, ok := errors.AsType[*ArchiveError](err); ok {
		return nil, "", failed.For(words)
	}
	name := text(asked["archiveName"])
	switch {
	case !isName(name):
		name = archive.name
	case !strings.HasSuffix(strings.ToLower(name), ".zip"):
		name += ".zip"
	}
	return archive, name, nil
}

// transferID is what a device calls an upload, so that its parts are known apart.
var transferID = regexp.MustCompile(`^[a-zA-Z0-9_-]{8,64}$`)

// receive saves a file where the device wants it: in a folder it named, in its project, or in the inbox.
func (s *Service) receive(asked *lane.Incoming, device devices.Device) {
	meta := asked.Meta
	offer := Offer{ID: text(meta["transferId"]), Name: text(meta["filename"]), Size: count(meta["sizeBytes"])}
	switch {
	case !isName(offer.Name):
		asked.Reject(invalid("Invalid filename"))
		return
	case offer.Size < 0:
		asked.Reject(invalid("Invalid sizeBytes"))
		return
	}
	if sum := text(meta["sha256"]); isSum(sum) {
		offer.Sum = strings.ToLower(sum)
	}
	if !transferID.MatchString(offer.ID) {
		offer.ID = rand.Text()
	}
	inbox, project := s.Inbox(), text(meta["projectPath"])
	path := inbox.Path()
	if wanted := text(meta["targetDir"]); wanted != "" {
		var err error
		if path, _, err = resolve(wanted, project); err != nil {
			asked.Reject(invalid("Invalid targetDir"))
			return
		}
	} else if isProject(project) {
		path = project
	}
	folder, err := openFolder(path)
	if err != nil {
		asked.Reject(&rpc.Error{Code: "forbidden", Message: "Unable to prepare target directory"})
		return
	}
	defer folder.Close()
	askFirst := inbox.Ask && sameFolder(folder.path, inbox.Path())
	stream := asked.Accept()
	if askFirst && !s.allowed(stream, offer, device) {
		return
	}

	part := ".kettu-upload-" + offer.ID + "-" + rand.Text() + ".part"
	saved, err := s.save(stream, folder, part, offer, text(meta["overwrite"]) == "replace")
	if err == nil {
		finish(stream, saved)
		return
	}
	folder.drop(part)
	failed, told := errors.AsType[*failure](err)
	switch {
	case errors.Is(err, errGone):
	case !told:
		stream.Cancel(&rpc.Error{Code: "internal", Message: why(err)})
	default:
		fail(stream, failed)
	}
}

// saved is the last line of an upload.
type saved struct {
	Done bool   `json:"done"`
	Path string `json:"savedPath"`
	Name string `json:"savedName"`
	Size int64  `json:"bytesWritten"`
	Sum  string `json:"sha256"`
}

// save receives a file as a part beside its place, and gives it its name once all of it is on the disk.
func (s *Service) save(stream *lane.Stream, folder *folder, name string, offer Offer, replace bool) (*saved, error) {
	file, err := folder.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, onlyMine)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	if say(stream, ready{OK: true}) != nil {
		return nil, errGone
	}
	part := newPart(file, offer.Size)
	if err := part.take(stream); err != nil {
		return nil, err
	}
	sum := part.digest()
	switch {
	case stream.Err() != nil:
		return nil, errGone
	case part.size != offer.Size:
		return nil, &failure{"size_mismatch", "Incomplete file upload"}
	case offer.Sum != "" && sum != offer.Sum:
		return nil, &failure{"checksum_mismatch", "SHA-256 mismatch"}
	}
	err = file.Sync()
	if err == nil {
		var info fs.FileInfo
		if info, err = file.Stat(); err == nil && info.Size() != offer.Size {
			err = fmt.Errorf("Persisted file size mismatch: expected %d bytes on disk, found %d", offer.Size, info.Size())
		}
	}
	err = cmp.Or(err, file.Close())
	if err == nil {
		if as := offer.Name; replace {
			err = folder.move(name, as)
		} else if as, err = folder.place(name, as); err == nil {
			offer.Name = as
		}
	}
	if err != nil {
		return nil, &failure{"io_error", why(err)}
	}
	return &saved{true, folder.pathOf(offer.Name), offer.Name, part.size, sum}, nil
}
