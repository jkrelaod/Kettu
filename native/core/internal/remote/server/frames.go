package server

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/rpc"
)

// FramePath is where the direct port has the files of artifacts, each below a token of its own. The page
// of an artifact is of no origin and says nothing of who asks, so that the token alone does.
const FramePath = "/frame/"

const (
	// mostFrames is how many a session keeps open. Another one closes its oldest.
	mostFrames = 64
	// mostStream is how long the name of a stream of a page may be.
	mostStream = 128
	// runtimeVersion is that of the messages between a page and the app.
	runtimeVersion = 1
)

var (
	artifactID = regexp.MustCompile(`^art_[0-9A-HJKMNP-TV-Z]{26}$`)
	messageID  = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,64}$`)
)

// frame is an artifact that a session has open in a browser.
type frame struct {
	token    string
	session  *session
	artifact string
	// loose is for one of whose pages could send what it reads elsewhere. It is offered nothing that reads
	// beyond the artifact until it is opened anew.
	loose bool
}

// frames are those of all sessions, the oldest first.
type frames struct {
	mu  sync.Mutex
	all []*frame
}

func (f *frames) open(s *session, artifact string) string {
	token := make([]byte, 32)
	rand.Read(token)
	opened := &frame{token: base64.RawURLEncoding.EncodeToString(token), session: s, artifact: artifact}
	f.mu.Lock()
	defer f.mu.Unlock()
	own := 0
	for _, frame := range f.all {
		if frame.session == s {
			own++
		}
	}
	f.all = slices.DeleteFunc(f.all, func(frame *frame) bool {
		oldest := frame.session == s && own >= mostFrames
		if oldest {
			own--
		}
		return oldest
	})
	f.all = append(f.all, opened)
	return opened.token
}

func (f *frames) find(token string) *frame {
	f.mu.Lock()
	defer f.mu.Unlock()
	if at := slices.IndexFunc(f.all, func(frame *frame) bool { return frame.token == token }); at >= 0 {
		return f.all[at]
	}
	return nil
}

// close ends those of a session, or only the one with this token.
func (f *frames) close(s *session, token string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.all = slices.DeleteFunc(f.all, func(frame *frame) bool {
		return frame.session == s && (token == "" || frame.token == token)
	})
}

// loosen notes that a page of the frame may load from elsewhere.
func (f *frames) loosen(frame *frame) {
	f.mu.Lock()
	defer f.mu.Unlock()
	frame.loose = true
}

func (f *frames) isLoose(frame *frame) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return frame.loose
}

// FrameFile is what to answer a browser with that asks for a file of an artifact.
type FrameFile struct {
	// Type is the media type. Text is all of the file, unless File is where it lies on disk or Viewer its
	// name among those of the artifacts that have a type.
	Type   string `json:"type"`
	Text   string `json:"text"`
	File   string `json:"file"`
	Viewer string `json:"viewer"`
	// Strict is for an artifact that reads beyond its files. Its pages load nothing from elsewhere.
	Strict bool `json:"strict"`
	// Loose is for a page that may, and could so send there what it reads.
	Loose    bool `json:"loose"`
	TooLarge bool `json:"tooLarge"`
}

// FrameFile asks the agent host for the file at a path of the frame that a token names, escaped and with its
// query. It is nil when there is none.
func (s *Server) FrameFile(ctx context.Context, token, path, locale string) (*FrameFile, error) {
	frame := s.frames.find(token)
	if frame == nil {
		return nil, nil
	}
	result, failed := frame.session.ask(ctx, "artifacts.served", struct {
		ID     string `json:"id"`
		Path   string `json:"path"`
		Locale string `json:"locale"`
	}{frame.artifact, path, locale})
	if failed != nil {
		return nil, errors.New(english(failed))
	}
	if result.IsNull() {
		return nil, nil
	}
	file := new(FrameFile)
	if err := json.Unmarshal(result, file); err != nil {
		return nil, err
	}
	if file.Loose {
		s.frames.loosen(frame)
	}
	return file, nil
}

// openFrame gives the device the path of an artifact's files, once the agent host finds the artifact.
func (s *session) openFrame(m message) {
	id := m.id
	artifact, _ := m.params.Fields("id")[0].String()
	if !artifactID.MatchString(artifact) {
		s.fail(id, &rpc.Error{Code: "invalid_params", Message: "id must be an artifact id"})
		return
	}
	go func() {
		_, failed := s.ask(s.ctx, "artifacts.content", struct {
			ID string `json:"id"`
		}{artifact})
		if failed != nil {
			s.fail(id, failed)
			return
		}
		token := s.server.frames.open(s, artifact)
		s.mu.Lock()
		over := s.stage == closed
		s.mu.Unlock()
		if over { // Maybe before there was a frame to end with it.
			s.server.frames.close(s, "")
			return
		}
		s.answer(id, js.Value(js.Stringify(struct {
			Path string `json:"path"`
		}{FramePath + token + "/"})))
	}()
}

// tokenIn is the token in the path of a frame, or "".
func tokenIn(path js.Value) string {
	text, _ := path.String()
	token, isFrame := strings.CutPrefix(text, FramePath)
	token, ends := strings.CutSuffix(token, "/")
	if !isFrame || !ends {
		return ""
	}
	return token
}

func (s *session) closeFrame(m message) {
	if token := tokenIn(m.params.Fields("path")[0]); token != "" {
		s.server.frames.close(s, token)
	}
	s.answer(m.id, nil)
}

// header begins each answer to a page's message. One that cannot be read has an empty id.
type header struct {
	V  int64  `json:"v"`
	ID string `json:"id"`
	OK bool   `json:"ok"`
}

// frameRuntime passes on what a page of a frame asks the app for, as it was written.
func (s *session) frameRuntime(m message) {
	fields := m.params.Fields("path", "message", "stream")
	asked, stream := fields[1], fields[2]
	frame := s.server.frames.find(tokenIn(fields[0]))
	if frame == nil || frame.session != s {
		s.fail(m.id, s.server.Texts.Error("not_found", "remote.noFrame"))
		return
	}
	if name, ok := stream.String(); stream.Exists() && (!ok || js.Len(name) > mostStream) {
		s.fail(m.id, &rpc.Error{Code: "invalid_params", Message: "stream must be a short name"})
		return
	}
	parts := asked.Fields("v", "id", "kind", "cap")
	if of, _ := parts[3].String(); (of == "files" || of == "sample") && s.server.frames.isLoose(frame) {
		begin := header{V: runtimeVersion}
		if v, ok := parts[0].SafeInteger(); ok && v >= 1 {
			begin.V = v
		}
		if id, _ := parts[1].String(); messageID.MatchString(id) {
			begin.ID = id
		}
		if kind, _ := parts[2].String(); kind == "use" {
			begin.OK = true
			s.answer(m.id, js.Value(js.Stringify(struct {
				header
				Value js.Value `json:"value"`
			}{begin, js.Value("null")})))
			return
		}
		s.answer(m.id, js.Value(js.Stringify(struct {
			header
			Error *rpc.Error `json:"error"`
		}{begin, &rpc.Error{Code: "not_allowed", Message: s.server.Texts.Say("remote.reopenArtifact")}})))
		return
	}
	s.forward(read(js.Value(js.Stringify(struct {
		Type   string `json:"type"`
		ID     int64  `json:"id"`
		Method string `json:"method"`
		Params any    `json:"params"`
	}{"request", m.id, "artifacts.runtime", struct {
		Artifact string   `json:"artifactId"`
		Message  js.Value `json:"message,omitzero"`
		Stream   js.Value `json:"stream,omitzero"`
	}{frame.artifact, asked, stream}}))))
}
