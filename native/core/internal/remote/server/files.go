package server

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"

	"github.com/kettuai/kettu/native/core/internal/disk"
	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/rpc"
	"github.com/kettuai/kettu/native/core/internal/remote/transfer"
)

// mostStreams is how many files a session reads at once, and how many of those the agent host allows.
const mostStreams = 16

// slots are the places for streams of one kind.
type slots chan struct{}

func (s slots) take() bool {
	select {
	case s <- struct{}{}:
		return true
	default:
		return false
	}
}

func (s slots) give() { <-s }

// reading is a download of what is read while it is sent.
type reading struct {
	io.Reader
	file io.Closer
	// left is how much there is still to read, or -1 when nobody knows.
	left int64
}

func (r *reading) next(length int) ([]byte, error) {
	if r.left >= 0 {
		length = int(min(int64(length), r.left))
	}
	if length == 0 {
		return nil, io.EOF
	}
	part := make([]byte, length)
	n, err := io.ReadFull(r, part)
	if r.left >= 0 {
		r.left -= int64(n)
	}
	if n > 0 {
		return part[:n], nil // What went wrong comes again after this.
	}
	return nil, err
}

func (r *reading) Close() error { return r.file.Close() }

// span is the part of a file that a request asks for.
type span struct {
	offset int64
	// length is -1 for all that follows.
	length int64
}

func spanOf(params js.Value) (span, *rpc.Error) {
	wanted := span{0, -1}
	for i, value := range params.Fields("offset", "length") {
		if !value.Exists() {
			continue
		}
		n, ok := value.SafeInteger()
		if !ok || n < 0 {
			return span{}, invalid([]string{"offset", "length"}[i] + " must be a whole number of bytes")
		}
		if i == 0 {
			wanted.offset = n
		} else {
			wanted.length = n
		}
	}
	return wanted, nil
}

func invalid(message string) *rpc.Error { return &rpc.Error{Code: "invalid_params", Message: message} }

// of is the part within a file of this size.
func (s span) of(size int64) (span, *rpc.Error) {
	if s.offset > size {
		return span{}, invalid("offset is past the end of the file")
	}
	if left := size - s.offset; s.length < 0 || s.length > left {
		s.length = left
	}
	return s, nil
}

// kind is the answer for a file that is not read.
type kind struct {
	Kind string `json:"kind"`
}

// following is what an answer has of the bytes that follow it.
type following struct {
	Offset int64    `json:"offset"`
	Length int64    `json:"length"`
	Bytes  streamed `json:"bytes"`
}

// streamPart begins the stream of a part of a file.
func (s *session) streamPart(file *os.File, part span) (*download, following) {
	d := s.downloads.begin(s.ctx, part.length, &reading{io.NewSectionReader(file, part.offset, part.length), file, part.length})
	return d, following{part.offset, part.length, streamed{d.stream, part.length}}
}

// withStream answers a request with a stream behind its result, unless the device has enough of those
// already.
func (s *session) withStream(m message, places slots, begin func() (result any, bytes *download, failed *rpc.Error)) {
	if !places.take() {
		s.fail(m.id, s.server.Texts.Error("busy", "remote.mediaBusy"))
		return
	}
	defer places.give()
	result, bytes, failed := begin()
	if failed != nil {
		s.fail(m.id, failed)
		return
	}
	s.answer(m.id, js.Value(js.Stringify(result)))
	if bytes != nil {
		s.sendStream(bytes)
	}
}

// readFile sends a file of this computer.
func (s *session) readFile(m message) {
	part, failed := spanOf(m.params)
	if failed != nil {
		s.fail(m.id, failed)
		return
	}
	s.withStream(m, s.files, func() (any, *download, *rpc.Error) {
		named := m.params.Fields("path", "projectPath")
		path, _ := named[0].String()
		project, _ := named[1].String()
		file, err := transfer.Open(path, project)
		switch {
		case err == nil:
		case errors.Is(err, transfer.ErrPath):
			return nil, nil, invalid("Invalid file path")
		case errors.Is(err, transfer.ErrOutside):
			return nil, nil, invalid("File path escapes project root")
		case errors.Is(err, transfer.ErrFolder):
			return kind{"is_directory"}, nil, nil
		case errors.Is(err, fs.ErrPermission):
			return kind{"forbidden"}, nil, nil
		default:
			return kind{"not_found"}, nil, nil
		}
		part, failed := part.of(file.Info.Size())
		if failed != nil {
			file.Close()
			return nil, nil, failed
		}
		d, bytes := s.streamPart(file.File, part)
		return struct {
			Kind    string  `json:"kind"`
			Name    string  `json:"name"`
			Size    int64   `json:"size"`
			Changed float64 `json:"mtimeMs"`
			following
		}{"granted", file.Name, file.Info.Size(), transfer.Milliseconds(file.Info.ModTime()), bytes}, d, nil
	})
}

// archiveFiles sends files and folders of this computer as one archive, which is made on its way.
func (s *session) archiveFiles(m message) {
	s.withStream(m, s.files, func() (any, *download, *rpc.Error) {
		archive, name, failed := transfer.Requested(m.params.Object(), s.server.Texts)
		if failed != nil {
			return nil, nil, failed
		}
		if archive.Len() == 0 {
			return kind{"not_found"}, nil, nil
		}
		d := s.downloads.begin(s.ctx, -1, &reading{archive, archive, -1})
		return struct {
			Kind  string `json:"kind"`
			Name  string `json:"archiveName"`
			Count int    `json:"entryCount"`
			Bytes struct {
				Stream uint32 `json:"$stream"`
			} `json:"bytes"`
		}{"granted", name, archive.Len(), struct {
			Stream uint32 `json:"$stream"`
		}{d.stream}}, d, nil
	})
}

// readMedia sends a picture, a sound or a film of a session. The agent host tells whether the device may
// have it, as it does for a window of this computer, and the device never hears where it is.
func (s *session) readMedia(m message) {
	part, failed := spanOf(m.params)
	if failed != nil {
		s.fail(m.id, failed)
		return
	}
	s.withStream(m, s.media, func() (any, *download, *rpc.Error) {
		asked := m.params.Fields("projectPath", "path", "sessionId", "grantSessionId")
		answer, failed := s.ask(s.ctx, "media.authorize", struct {
			Project js.Value `json:"projectPath,omitzero"`
			Path    js.Value `json:"path,omitzero"`
			Session js.Value `json:"sessionId,omitzero"`
			Grant   js.Value `json:"grantSessionId,omitzero"`
		}{asked[0], asked[1], asked[2], asked[3]})
		if failed != nil {
			return nil, nil, failed
		}
		fields := answer.Fields("kind", "file")
		if what, _ := fields[0].String(); what != "granted" {
			return struct {
				Kind js.Value `json:"kind,omitzero"`
			}{fields[0]}, nil, nil
		}
		granted := fields[1]
		known := granted.Fields("path", "size", "mtimeMs")
		path, _ := known[0].String()
		file, err := transfer.OpenGranted(path)
		if err != nil {
			return kind{"not_found"}, nil, nil
		}
		info := file.Info
		part, failed := part.of(info.Size())
		if failed != nil {
			file.Close()
			return nil, nil, failed
		}
		changed := transfer.Milliseconds(info.ModTime())
		now := map[string]any{"size": info.Size(), "mtimeMs": changed}
		size, _ := known[1].SafeInteger()
		if then, ok := known[2].Number(); size != info.Size() || ok && then != changed {
			// The agent host named a version that is gone.
			now["version"] = fmt.Sprintf("%d:%s:%s", info.Size(), js.FormatNumber(changed),
				js.FormatNumber(transfer.Milliseconds(disk.ChangedAt(file.File))))
		}
		d, bytes := s.streamPart(file.File, part)
		return struct {
			Kind  string   `json:"kind"`
			Media js.Value `json:"media"`
			following
		}{"granted", js.Spread(granted.With("path", nil), js.Value(js.Stringify(now))), bytes}, d, nil
	})
}
