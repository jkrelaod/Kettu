package web

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/kettuai/kettu/native/core/internal/remote/server"
)

// site is a Server at a port of its own.
type site struct {
	*Server
	t    *testing.T
	root string
	at   string
	// browsers is how many connections are of browsers, and refused how many were turned away.
	browsers, refused atomic.Int32
	files             map[string]*server.FrameFile
}

func start(t *testing.T) *site {
	t.Helper()
	s := &site{t: t, root: t.TempDir(), files: map[string]*server.FrameFile{}}
	s.put("index.html", "<title>Kettu</title>"+strings.Repeat("<p>", 99))
	s.Server = New(Options{
		Config: Config{Root: s.root, Viewers: s.root,
			Types: map[string]string{".html": "text/html; charset=utf-8", ".js": "text/javascript; charset=utf-8", ".png": "image/png"},
			Page:  map[string]string{"X-Frame-Options": "DENY"}, Worker: "/assets/worker-",
			Shell: Shell{"/_kettu/frame-plugin", "<html>", map[string]string{"X-Shell": "yes"}},
			Frame: Frame{map[string]string{"X-Framed": "yes"}, "sandbox", "default-src 'self'", "default-src 'self' cdn.example"},
			Texts: map[string]map[string]string{"en": {"remote.pageNotFound": "Not found."}, "zh-CN": {"remote.pageNotFound": "没有这个页面。"}}},
		Admit: func(address netip.Addr) (func(), bool) { return func() {}, address.IsLoopback() },
		Serve: func(transport server.Transport, from server.Origin) {
			defer transport.Close()
			for {
				message, err := transport.Read()
				if err != nil || transport.Write(message) != nil {
					return
				}
			}
		},
		Refused: func() { s.refused.Add(1) },
		Framed: func(_ context.Context, token, path, locale string) (*server.FrameFile, error) {
			if found := s.files[path]; token == "token" && found != nil {
				copied := *found
				return &copied, nil
			}
			return nil, nil
		},
		Log: func(_, text string) { t.Error(text) },
	})
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s.at = listener.Addr().String()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			s.browsers.Add(1)
			go s.Take(conn, func() { s.browsers.Add(-1) })
		}
	}()
	t.Cleanup(func() { listener.Close(); s.CloseAll() })
	return s
}

func (s *site) put(name, text string) string {
	s.t.Helper()
	name = filepath.Join(s.root, name)
	os.MkdirAll(filepath.Dir(name), 0o755)
	if err := os.WriteFile(name, []byte(text), 0o644); err != nil {
		s.t.Fatal(err)
	}
	return name
}

// ask makes a request, with headers each given as its name and value.
func (s *site) ask(method, path string, headers ...string) (*http.Response, string) {
	s.t.Helper()
	request, _ := http.NewRequest(method, "http://"+s.at+path, nil)
	for i := 0; i < len(headers); i += 2 {
		request.Header.Set(headers[i], headers[i+1])
	}
	client := http.Transport{DisableCompression: true, DisableKeepAlives: true}
	response, err := client.RoundTrip(request)
	if err != nil {
		s.t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	return response, string(body)
}

func TestServesTheWebClient(t *testing.T) {
	s := start(t)
	s.put("assets/app-Ab_-3456.js", "app")
	s.put("assets/plain.js", "plain")
	s.put("assets/worker-12345678.js", "worker")
	os.Symlink("/etc/hosts", filepath.Join(s.root, "link.js"))
	for path, want := range map[string]string{
		"/": "no-cache", "/pair?code=1": "no-cache", "/assets/app-Ab_-3456.js": "public, max-age=31536000, immutable",
		"/assets/plain.js": "no-cache", "/assets/none.js": "404", "/assets/": "404", "/none.js": "404", "/api/x": "404", "/link.js": "404",
		"/../../etc/hosts": "no-cache", "/%2e%2e/%2e%2e/etc/hosts": "no-cache",
	} {
		response, body := s.ask("GET", path)
		got := response.Header.Get("Cache-Control")
		if response.StatusCode == 404 {
			got = "404"
		}
		if got != want || response.Header.Get("X-Frame-Options") != "DENY" || strings.Contains(body, "localhost") {
			t.Errorf("%s is %s: %.60s", path, got, body)
		}
	}
	if response, _ := s.ask("GET", "/assets/worker-12345678.js"); response.Header.Get("Service-Worker-Allowed") != "/" {
		t.Error("the worker may not answer for the site")
	}
	if response, _ := s.ask("POST", "/"); response.StatusCode != 405 || response.Header.Get("Allow") != "GET, HEAD" {
		t.Errorf("a POST is %s", response.Status)
	}
	if response, body := s.ask("GET", "/_kettu/frame-plugin"); body != "<html>" || response.Header.Get("X-Shell") != "yes" || response.Header.Get("X-Frame-Options") != "" {
		t.Errorf("the shell of plugins is %q", body)
	}
	if response, body := s.ask("HEAD", "/"); body != "" || response.ContentLength != 20+3*99 {
		t.Errorf("a HEAD says %d: %q", response.ContentLength, body)
	}
}

func TestKnowsAChangedFile(t *testing.T) {
	s := start(t)
	plain := func(body string) string {
		from, err := gzip.NewReader(strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		text, _ := io.ReadAll(from)
		return string(text)
	}
	response, body := s.ask("GET", "/", "Accept-Encoding", "gzip, br")
	if response.Header.Get("Content-Encoding") != "gzip" || !strings.HasPrefix(plain(body), "<title>Kettu") || len(body) != int(response.ContentLength) {
		t.Errorf("is %q", body)
	}
	tag := response.Header.Get("ETag")
	if response, body := s.ask("GET", "/", "If-None-Match", `"x", `+tag); response.StatusCode != 304 || body != "" {
		t.Errorf("is %s though nothing changed", response.Status)
	}
	s.put("index.html", "<title>New</title>"+strings.Repeat("<p>", 99))
	response, body = s.ask("GET", "/", "If-None-Match", tag, "Accept-Encoding", "gzip")
	if response.StatusCode != 200 || !strings.HasPrefix(plain(body), "<title>New") || response.Header.Get("ETag") == tag {
		t.Errorf("is %s though it changed", response.Status)
	}
	if response, _ := s.ask("GET", "/", "Accept-Encoding", "gzip;q=0, *"); response.Header.Get("Content-Encoding") != "" {
		t.Error("is compressed for a browser that does not take it so")
	}
}

func TestServesArtifactsApart(t *testing.T) {
	s := start(t)
	movie := s.put("movie", "0123456789")
	s.files["/?page=0.1"] = &server.FrameFile{Type: "text/html", Text: "<p>", Loose: true}
	s.files["/movie.mp4"] = &server.FrameFile{Type: "video/mp4", File: movie, Strict: true}
	s.files["/big"] = &server.FrameFile{TooLarge: true}
	s.files["/viewer"] = &server.FrameFile{Type: "text/javascript", Viewer: "view.js"}
	s.files["/gone"] = &server.FrameFile{Type: "text/javascript", Viewer: "../view.js"}
	s.put("view.js", "view")

	response, body := s.ask("GET", "/frame/token/?page=0.1", "Origin", "null")
	policy := "sandbox; default-src " + s.at + "/frame/token/ cdn.example"
	if body != "<p>" || response.Header.Get("Content-Security-Policy") != policy || response.Header.Get("Access-Control-Allow-Origin") != "null" ||
		response.Header.Get("X-Framed") != "yes" || response.Header.Get("X-Frame-Options") != "" || response.Header.Get("Cache-Control") != "no-store" {
		t.Errorf("the page is %q with %v", body, response.Header)
	}
	if response, _ := s.ask("GET", "/frame/token/none", "Origin", "http://other.example"); response.StatusCode != 404 || response.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Errorf("another site reads %v", response.Header)
	}
	if got := s.policy("[::1]:80", "/frame/token/", true); got != "sandbox; default-src 'self'" {
		t.Errorf("the policy at an IPv6 address is %s", got)
	}
	for path, want := range map[string]int{"/frame/other/movie.mp4": 404, "/frame/token/big": 413, "/frame/token/viewer": 200, "/frame/token/gone": 404} {
		if response, _ := s.ask("GET", path); response.StatusCode != want {
			t.Errorf("%s is %s", path, response.Status)
		}
	}
	for _, test := range []struct {
		asked, want, body string
	}{
		{"", "", "0123456789"}, {"bytes=2-4", "bytes 2-4/10", "234"}, {"bytes=7-", "bytes 7-9/10", "789"}, {"bytes=-3", "bytes 7-9/10", "789"},
		{"bytes=-30", "bytes 0-9/10", "0123456789"}, {"bytes=8-99999999999999999999", "bytes 8-9/10", "89"}, {"bytes=10-", "bytes */10", ""},
		{"bytes=-0", "bytes */10", ""}, {"bytes=4-2", "", "0123456789"}, {"bytes=0-1,4-5", "", "0123456789"},
	} {
		response, body := s.ask("GET", "/frame/token/movie.mp4", "Range", test.asked)
		if response.Header.Get("Content-Range") != test.want || body != test.body {
			t.Errorf("%s gives %q of %q", test.asked, body, response.Header.Get("Content-Range"))
		}
	}
}

func TestSpeaksTheBrowsersLanguage(t *testing.T) {
	for header, want := range map[string]string{
		"": "en", "zh-CN": "zh-CN", "zh": "zh-CN", "zh-TW, zh-Hant-CN, zh-HK": "en", "zh-Hans-TW": "zh-CN", "fr, zh-SG;q=0.5": "zh-CN",
		"en;q=0.5, zh-CN;q=0.9": "zh-CN", "zh-CN;q=0, fr": "en", "zh-CN;q=0.8, en;q=0.8": "zh-CN", "zh-CN;q=abc, en;q=0.9": "zh-CN",
		"*, zh-CN;q=0.5": "en", strings.Repeat("fr;q=0.1,", 500) + "zh-CN": "en",
	} {
		if got := language(header); got != want {
			t.Errorf("%.40q is %s", header, got)
		}
	}
}

func TestAChannelIsOfThisSiteAlone(t *testing.T) {
	s := start(t)
	dial := func(origin string) (*websocket.Conn, error) {
		options := &websocket.DialOptions{HTTPHeader: http.Header{}}
		if origin != "" {
			options.HTTPHeader.Set("Origin", origin)
		}
		conn, _, err := websocket.Dial(t.Context(), "ws://"+s.at+"/channel", options)
		return conn, err
	}
	var own *websocket.Conn
	for origin, want := range map[string]bool{"": true, "http://" + s.at: true, "http://other.example": false, "null": false, "https://" + s.at: true, "file://" + s.at: false} {
		conn, err := dial(origin)
		if (err == nil) != want {
			t.Errorf("a page of %q connects: %v", origin, err)
		}
		if conn != nil {
			own = conn
		}
	}
	if s.refused.Load() != 3 {
		t.Errorf("%d were turned away", s.refused.Load())
	}
	// It is no browser's request any more, and goes on without them.
	until(t, "no connection is of a browser", func() bool { return s.browsers.Load() == 0 })
	s.CloseAll()
	message := bytes.Repeat([]byte("m"), 65535)
	if err := own.Write(t.Context(), websocket.MessageBinary, message); err != nil {
		t.Fatal(err)
	}
	own.SetReadLimit(-1)
	if _, got, err := own.Read(t.Context()); !bytes.Equal(got, message) {
		t.Errorf("hears %d bytes, %v", len(got), err)
	}
	if response, _ := s.ask("GET", "/"); response.StatusCode != 200 {
		t.Error("serves nobody after all were closed")
	}
}

func TestBrowsersMayNotStay(t *testing.T) {
	s := start(t)
	slow, err := net.Dial("tcp4", s.at)
	if err != nil {
		t.Fatal(err)
	}
	defer slow.Close()
	io.WriteString(slow, "POST / HTTP/1.1\r\nHost: a\r\nContent-Length: 100\r\n\r\nabc")
	slow.SetReadDeadline(time.Now().Add(2 * time.Second))
	if answer, err := io.ReadAll(slow); !strings.HasPrefix(string(answer), "HTTP/1.1 405") || err != nil {
		t.Errorf("a body holds the connection: %q, %v", answer, err)
	}
	until(t, "the first is over", func() bool { return s.browsers.Load() == 0 })
	kept, _ := net.Dial("tcp4", s.at)
	defer kept.Close()
	io.WriteString(kept, "GET / HT")
	until(t, "it is taken", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return len(s.left) == 1
	})
	s.CloseAll()
	until(t, "it is over", func() bool { return s.browsers.Load() == 0 })
}

func until(t *testing.T, what string, is func() bool) {
	t.Helper()
	for range 400 {
		if is() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("not yet: " + what)
}
