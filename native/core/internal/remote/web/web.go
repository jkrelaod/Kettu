// Package web is what browsers get at the direct port: the web client, the artifacts it has open, and
// its channel as a WebSocket.
package web

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/kettuai/kettu/native/core/internal/remote/direct"
	"github.com/kettuai/kettu/native/core/internal/remote/server"
	"github.com/kettuai/kettu/native/core/internal/remote/state"
	"github.com/kettuai/kettu/native/core/internal/remote/wire"
)

const (
	// requestFor is how long a request may take to come, and idleFor how long a connection waits for the
	// next one.
	requestFor = 5 * time.Second
	idleFor    = 10 * time.Second
	// mostHeader is how long the headers of a request may be.
	mostHeader = 16 << 10
)

// Config is what the app says of its pages.
type Config struct {
	// Root has the files of the web client, and Viewers those of the artifacts that have a type. Either
	// is "" in a build without them.
	Root    string `json:"root"`
	Viewers string `json:"viewers"`
	// Types are the media types by what a file's name ends in.
	Types map[string]string `json:"types"`
	// Page are the headers of every answer but those of Shell and Frame.
	Page map[string]string `json:"page"`
	// Worker is what the names of the service worker begin with, which answers for the whole site.
	Worker string `json:"worker"`
	Shell  Shell  `json:"shell"`
	Frame  Frame  `json:"frame"`
	// Texts are what users read, by language and key.
	Texts map[string]map[string]string `json:"texts"`
}

// Shell is the empty page that a plugin's own page is written into.
type Shell struct {
	Path    string            `json:"path"`
	HTML    string            `json:"html"`
	Headers map[string]string `json:"headers"`
}

// Frame is how the files of an artifact are answered.
type Frame struct {
	Headers map[string]string `json:"headers"`
	// Policy is the first part of their content policy. Strict is the rest for an artifact that reads
	// beyond its files, and Loose for any other.
	Policy string `json:"policy"`
	Strict string `json:"strict"`
	Loose  string `json:"loose"`
}

// Options are what a Server works with.
type Options struct {
	Config
	// Admit lets the handshake of a WebSocket begin.
	Admit func(address netip.Addr) (over func(), ok bool)
	// Serve has the connection of a device and returns once it is over, and Refused counts one that was
	// turned away.
	Serve   func(transport server.Transport, from server.Origin)
	Refused func()
	// Framed is the file at a path of the artifact that a token is for; nil when there is none.
	Framed func(ctx context.Context, token, path, locale string) (*server.FrameFile, error)
	Log    state.Log
}

// Server answers browsers.
type Server struct {
	Options
	client, viewers folder

	mu   sync.Mutex
	http *http.Server
	// in has the connections for http, and left is called once one is over or a device's.
	in   *handed
	left map[net.Conn]func()
}

// New is a Server that answers the connections it is given.
func New(options Options) *Server {
	return &Server{Options: options, client: folder{root: options.Root, types: options.Types},
		viewers: folder{root: options.Viewers, types: options.Types}, left: map[net.Conn]func(){}}
}

// Take answers a connection.
func (s *Server) Take(conn net.Conn, left func()) {
	s.mu.Lock()
	if s.http == nil {
		s.in = &handed{conns: make(chan net.Conn), over: make(chan struct{})}
		s.http = &http.Server{Handler: s, ReadHeaderTimeout: requestFor, IdleTimeout: idleFor, MaxHeaderBytes: mostHeader,
			DisableGeneralOptionsHandler: true, ConnState: s.changed, Protocols: new(http.Protocols),
			// It tells of every browser that left early.
			ErrorLog: log.New(io.Discard, "", 0)}
		s.http.Protocols.SetHTTP1(true)
		go s.http.Serve(s.in)
	}
	s.left[conn] = left
	in := s.in
	s.mu.Unlock()
	select {
	case in.conns <- conn:
	case <-in.over:
		conn.Close()
		s.changed(conn, http.StateClosed)
	}
}

func (s *Server) changed(conn net.Conn, state http.ConnState) {
	if state != http.StateClosed && state != http.StateHijacked {
		return
	}
	s.mu.Lock()
	left := s.left[conn]
	delete(s.left, conn)
	s.mu.Unlock()
	if left != nil {
		left()
	}
}

// CloseAll ends the connections of browsers. Those that became a device's go on.
func (s *Server) CloseAll() {
	s.mu.Lock()
	server := s.http
	s.http = nil
	// The server does not know of one that it takes at this moment.
	conns := slices.Collect(maps.Keys(s.left))
	s.mu.Unlock()
	if server != nil {
		server.Close()
	}
	for _, conn := range conns {
		conn.Close()
	}
}

// handed is a listener for connections that were taken elsewhere.
type handed struct {
	conns chan net.Conn
	once  sync.Once
	over  chan struct{}
}

func (h *handed) Accept() (net.Conn, error) {
	select {
	case conn := <-h.conns:
		return conn, nil
	case <-h.over:
		return nil, net.ErrClosed
	}
}

func (h *handed) Close() error {
	h.once.Do(func() { close(h.over) })
	return nil
}

func (h *handed) Addr() net.Addr { return &net.TCPAddr{} }

// frames is where the files of artifacts are, each below its token.
const frames = server.FramePath

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Body != http.NoBody {
		// Nobody reads it, and it may not keep the connection for long.
		http.NewResponseController(w).SetReadDeadline(time.Now().Add(time.Second))
		w.Header().Set("Connection", "close")
	}
	at := path.Clean(r.URL.Path)
	if at != "/" && strings.HasSuffix(r.URL.Path, "/") {
		at += "/"
	}
	token, below, framed := strings.Cut(strings.TrimPrefix(r.URL.EscapedPath(), frames), "/")
	switch {
	case at == "/channel" && strings.EqualFold(r.Header.Get("Upgrade"), "websocket"):
		s.channel(w, r)
	case r.Method != http.MethodGet && r.Method != http.MethodHead:
		w.Header().Set("Allow", "GET, HEAD")
		s.say(w, r, http.StatusMethodNotAllowed, "Only GET and HEAD are allowed.")
	case strings.HasPrefix(at, frames) && framed:
		s.artifact(w, r, token, "/"+below)
	case at == s.Shell.Path:
		answer(w, r, s.Shell.Headers, "text/html; charset=utf-8", []byte(s.Shell.HTML))
	default:
		s.page(w, r, at)
	}
}

func set(w http.ResponseWriter, headers map[string]string) {
	for name, value := range headers {
		w.Header().Set(name, value)
	}
}

// answer sends a body that is there as a whole.
func answer(w http.ResponseWriter, r *http.Request, headers map[string]string, kind string, body []byte) {
	set(w, headers)
	w.Header().Set("Content-Type", kind)
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		w.Write(body)
	}
}

// say answers with a line of text.
func (s *Server) say(w http.ResponseWriter, r *http.Request, status int, text string) {
	set(w, s.Page)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.Itoa(len(text)+1))
	w.WriteHeader(status)
	io.WriteString(w, text+"\n")
}

// text is one of the app's in the language of the browser.
func (s *Server) text(r *http.Request, key string) string {
	return s.Texts[language(r.Header.Get("Accept-Language"))][key]
}

func (s *Server) missing(w http.ResponseWriter, r *http.Request) {
	s.say(w, r, http.StatusNotFound, s.text(r, "remote.pageNotFound"))
}

// failed answers a request for what could not be read.
func (s *Server) failed(w http.ResponseWriter, r *http.Request, err error) {
	if r.Context().Err() != nil {
		return // Nobody waits for it any more.
	}
	s.Log("warn", "The web client could not be served: "+err.Error())
	s.say(w, r, http.StatusInternalServerError, s.text(r, "remote.pageUnreadable"))
}

// page answers with a file of the web client, or with the client itself for a path of its own.
func (s *Server) page(w http.ResponseWriter, r *http.Request, at string) {
	files, err := s.client.get()
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		s.Log("warn", "Cannot read the web client: "+err.Error())
	}
	index := files["/index.html"]
	if index == nil {
		s.say(w, r, http.StatusServiceUnavailable, s.text(r, "remote.pageNoWebClient"))
		return
	}
	found := files[at]
	if found == nil {
		if strings.HasPrefix(at, "/assets/") || !isPage(at) {
			s.missing(w, r)
			return
		}
		found = index
	}
	set(w, s.Page)
	if s.Worker != "" && strings.HasPrefix(at, s.Worker) {
		w.Header().Set("Service-Worker-Allowed", "/")
	}
	if named.MatchString(at) {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "no-cache")
	}
	if err := s.send(w, r, found, !named.MatchString(at)); err != nil {
		s.failed(w, r, err)
	}
}

// send sends a file of the client, compressed when the browser takes it so. With `again` the browser is to
// ask every time whether it changed. An error is given only before anything was sent.
func (s *Server) send(w http.ResponseWriter, r *http.Request, f *file, again bool) error {
	info, err := os.Stat(f.name)
	if err != nil {
		return err
	}
	isText := text.MatchString(f.kind)
	if isText {
		w.Header().Set("Vary", "Accept-Encoding")
	}
	if again {
		tag, err := f.etag(info)
		if err != nil {
			return err
		}
		w.Header().Set("ETag", tag)
		w.Header().Set("Last-Modified", info.ModTime().UTC().Format(http.TimeFormat))
		if has(r.Header.Get("If-None-Match"), tag) {
			w.WriteHeader(http.StatusNotModified)
			return nil
		}
	}
	if isText && takesGzip(r.Header.Get("Accept-Encoding")) {
		short, err := f.compressed(info)
		if err != nil {
			return err
		}
		if short != nil {
			answer(w, r, map[string]string{"Content-Encoding": "gzip"}, f.kind, short)
			return nil
		}
	}
	return whole(w, r, f.name, f.kind)
}

// has tells whether a browser has the file with this tag already.
func has(tags, tag string) bool {
	for one := range strings.SplitSeq(tags, ",") {
		if one = strings.TrimSpace(one); one == "*" || strings.TrimPrefix(one, "W/") == strings.TrimPrefix(tag, "W/") {
			return true
		}
	}
	return false
}

func takesGzip(encodings string) bool {
	any := false
	for part := range strings.SplitSeq(strings.ToLower(encodings), ",") {
		name, params, _ := strings.Cut(part, ";")
		takes := true
		for param := range strings.SplitSeq(params, ";") {
			if q, ok := strings.CutPrefix(strings.TrimSpace(param), "q="); ok {
				weight, err := strconv.ParseFloat(strings.TrimSpace(q), 64)
				takes = err == nil && weight > 0
				break
			}
		}
		switch strings.TrimSpace(name) {
		case "gzip":
			return takes
		case "*":
			any = takes
		}
	}
	return any
}

// whole sends a file from its beginning to its end.
func whole(w http.ResponseWriter, r *http.Request, name, kind string) error {
	from, info, err := open(name)
	if err != nil {
		return err
	}
	defer from.Close()
	w.Header().Set("Content-Type", kind)
	w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		io.CopyN(w, from, info.Size())
	}
	return nil
}

func open(name string) (*os.File, os.FileInfo, error) {
	from, err := os.Open(name)
	if err != nil {
		return nil, nil, err
	}
	info, err := from.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = fs.ErrInvalid
	}
	if err != nil {
		from.Close()
		return nil, nil, err
	}
	return from, info, nil
}

// host is how a browser writes the host it asks: a name or an address, and a port.
var host = regexp.MustCompile(`^(?:[A-Za-z0-9.-]+|\[[0-9A-Fa-f:.]+\])(?::[0-9]{1,5})?$`)

// artifact answers with a file of the artifact that a token is for. Its page is of an origin of its own.
func (s *Server) artifact(w http.ResponseWriter, r *http.Request, token, below string) {
	if !host.MatchString(r.Host) {
		s.say(w, r, http.StatusBadRequest, "The host is not valid.")
		return
	}
	// That origin is none, so that the page's requests for its own files come from another one. They may
	// read the answer, also when it is that there is no such file.
	w.Header().Set("Vary", "Origin")
	if r.Header.Get("Origin") == "null" {
		w.Header().Set("Access-Control-Allow-Origin", "null")
	}
	if r.URL.RawQuery != "" {
		below += "?" + r.URL.RawQuery
	}
	found, err := s.Framed(r.Context(), token, below, language(r.Header.Get("Accept-Language")))
	if err != nil {
		s.failed(w, r, err)
		return
	}
	if found != nil && found.Viewer != "" {
		files, err := s.viewers.get()
		if err != nil {
			s.Log("warn", "Cannot read the artifact viewers: "+err.Error())
		}
		if viewer := files["/"+found.Viewer]; viewer != nil {
			found.File = viewer.name
		} else {
			found = nil
		}
	}
	switch {
	case found == nil:
		s.missing(w, r)
		return
	case found.TooLarge:
		s.say(w, r, http.StatusRequestEntityTooLarge, "Payload too large.")
		return
	}
	set(w, s.Frame.Headers)
	w.Header().Set("Content-Security-Policy", s.policy(r.Host, frames+token+"/", found.Strict))
	w.Header().Set("Cache-Control", "no-store")
	if found.File == "" {
		answer(w, r, nil, found.Type, []byte(found.Text))
		return
	}
	send := part
	if found.Viewer != "" {
		send = whole
	}
	if err := send(w, r, found.File, found.Type); err != nil {
		s.failed(w, r, err)
	}
}

// policy is what the page of an artifact may load. Its own files are those below its token alone, where
// 'self' would be the whole web client. A policy cannot name an IPv6 address, where 'self' has to do.
func (s *Server) policy(host, folder string, strict bool) string {
	rest := s.Frame.Loose
	if strict {
		rest = s.Frame.Strict
	}
	if !strings.HasPrefix(host, "[") {
		rest = strings.ReplaceAll(rest, "'self'", host+folder)
	}
	return s.Frame.Policy + "; " + rest
}

// part sends a file, or the part of it that a request asks for, as a video does that is played from
// somewhere.
func part(w http.ResponseWriter, r *http.Request, name, kind string) error {
	from, info, err := open(name)
	if err != nil {
		return err
	}
	defer from.Close()
	size := info.Size()
	first, length, status := int64(0), size, http.StatusOK
	// The file has no tag that If-Range could name.
	if r.Method == http.MethodGet && r.Header.Get("If-Range") == "" {
		first, length, status = ranged(r.Header.Get("Range"), size)
	}
	w.Header().Set("Content-Type", kind)
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
	switch status {
	case http.StatusRequestedRangeNotSatisfiable:
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", size))
	case http.StatusPartialContent:
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", first, first+length-1, size))
	}
	w.WriteHeader(status)
	if _, err := from.Seek(first, io.SeekStart); err == nil && r.Method != http.MethodHead {
		io.CopyN(w, from, length)
	}
	return nil
}

var byteRange = regexp.MustCompile(`(?i)^\s*bytes=\s*(\d*)\s*-\s*(\d*)\s*$`)

// ranged is the part of a file of this size that a header asks for. More than one part, or what is not
// written right, gets all of it.
func ranged(header string, size int64) (first, length int64, status int) {
	parts := byteRange.FindStringSubmatch(header)
	if parts == nil || parts[1] == "" && parts[2] == "" {
		return 0, size, http.StatusOK
	}
	// One too long for a number is past the end of any file.
	from, _ := strconv.ParseInt(parts[1], 10, 64)
	to, _ := strconv.ParseInt(parts[2], 10, 64)
	switch {
	case parts[1] == "":
		from, to = max(0, size-to), size-1
		if parts[2] == "0" || from > to {
			return 0, 0, http.StatusRequestedRangeNotSatisfiable
		}
	case parts[2] == "":
		to = size - 1
	case to < from:
		return 0, size, http.StatusOK
	}
	if from >= size {
		return 0, 0, http.StatusRequestedRangeNotSatisfiable
	}
	return from, min(to, size-1) - from + 1, http.StatusPartialContent
}

// channel makes a request the connection of a device.
func (s *Server) channel(w http.ResponseWriter, r *http.Request) {
	address, _ := netip.ParseAddrPort(r.RemoteAddr)
	over, ok := func() {}, r.Method == http.MethodGet && sameOrigin(r)
	if ok {
		over, ok = s.Admit(address.Addr())
	}
	if !ok {
		s.Refused()
		panic(http.ErrAbortHandler) // It closes the connection without a word.
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true, // sameOrigin looked.
		CompressionMode:    websocket.CompressionDisabled,
	})
	if err != nil {
		over()
		return
	}
	s.Serve(direct.Settling(wire.WebSocket(conn, false), over), server.Origin{Path: server.Path{Via: server.Direct}})
}

// sameOrigin tells whether a page of this host opens the WebSocket. Only browsers say where a page is from,
// and only they can be led here by the page of another.
func sameOrigin(r *http.Request) bool {
	origins := r.Header.Values("Origin")
	if len(origins) == 0 {
		return true
	}
	page, err := url.Parse(origins[0])
	if err != nil || len(origins) > 1 || (page.Scheme != "http" && page.Scheme != "https") || r.Host == "" {
		return false
	}
	plain := func(host string) string {
		// The port that goes without saying may be said.
		return strings.ToLower(strings.TrimSuffix(host, map[string]string{"http": ":80", "https": ":443"}[page.Scheme]))
	}
	return plain(page.Host) == plain(r.Host)
}
