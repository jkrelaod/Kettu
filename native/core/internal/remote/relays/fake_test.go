package relays

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/coder/websocket"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/reach"
	"github.com/kettuai/kettu/native/core/internal/remote/reach/reachtest"
	"github.com/kettuai/kettu/native/core/internal/remote/relay"
)

// relayAt is one relay of a test, which speaks as a real one does.
type relayAt struct {
	t      *testing.T
	origin string

	mu sync.Mutex
	// features and regions are what it says of itself.
	features []string
	regions  []string
	// takes tells whether a token is good.
	takes  func(token string) bool
	silent bool
	down   bool
	// host is the socket that is signed in, and said all it said since, but pings.
	host *websocket.Conn
	said []string
	// deaf has it answer no ping.
	deaf    bool
	pings   int
	tries   int
	waiting map[string]chan *websocket.Conn
	last    int
}

// world is the network of a test: each name has a relay, and nothing else is there.
type world struct {
	t  *testing.T
	mu sync.Mutex
	at map[string]*relayAt
}

func newWorld(t *testing.T) *world { return &world{t: t, at: map[string]*relayAt{}} }

func (w *world) relay(origin string) *relayAt {
	r := &relayAt{t: w.t, origin: origin, waiting: map[string]chan *websocket.Conn{},
		features: []string{relay.HostsFeature}, takes: func(string) bool { return true }}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.at[strings.TrimPrefix(origin, "http://")+":80"] = r
	return r
}

func (w *world) net() *reach.Net {
	return reachtest.Net(func(address string) http.Handler {
		w.mu.Lock()
		r := w.at[address]
		w.mu.Unlock()
		if r == nil || r.isDown() {
			return nil
		}
		return r
	})
}

func (r *relayAt) isDown() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.down {
		r.tries++
	}
	return r.down
}

func (r *relayAt) ServeHTTP(w http.ResponseWriter, request *http.Request) {
	path := request.URL.Path
	if path == relay.InfoPath {
		r.mu.Lock()
		defer r.mu.Unlock()
		regions := []map[string]string{}
		for i, url := range r.regions {
			regions = append(regions, map[string]string{"id": fmt.Sprint("r", i), "url": url})
		}
		fmt.Fprint(w, js.Stringify(map[string]any{"relay": "kettu", "protocol": 1, "regions": regions, "features": r.features}))
		return
	}
	conn, err := websocket.Accept(w, request, nil)
	if err != nil {
		r.t.Error(err)
		return
	}
	if _, token, ok := strings.Cut(path, "/accept/"); ok {
		r.mu.Lock()
		device := r.waiting[token]
		r.mu.Unlock()
		if device == nil {
			conn.Close(4404, "")
			return
		}
		device <- conn
		return
	}
	r.serve(conn, strings.TrimPrefix(path, "/v1/hosts/"))
}

func (r *relayAt) serve(conn *websocket.Conn, id string) {
	ctx := context.Background()
	r.mu.Lock()
	r.tries++
	silent := r.silent
	r.mu.Unlock()
	const nonce = "a-nonce-of-some-length"
	if !silent {
		conn.Write(ctx, websocket.MessageText, []byte(`{"type":"challenge","nonce":"`+nonce+`"}`))
	}
	for {
		_, text, err := conn.Read(ctx)
		r.mu.Lock()
		if err != nil {
			if r.host == conn {
				r.host = nil
			}
			r.mu.Unlock()
			return
		}
		if string(text) == relay.Ping {
			r.pings++
			deaf := r.deaf
			r.mu.Unlock()
			if !deaf {
				conn.Write(ctx, websocket.MessageText, []byte(relay.Pong))
			}
			continue
		}
		r.said = append(r.said, string(text))
		said := js.ParseObject(text)
		kind, _ := said["type"].String()
		token, _ := said["token"].String()
		takes := kind == "profile" || r.takes(token)
		if kind == "sign-in" && takes {
			public, _ := said["publicKey"].String()
			signature, _ := said["signature"].String()
			key, _ := relay.Decode(public)
			signed, _ := relay.Decode(signature)
			if relay.HostID(key) != id || !ed25519.Verify(key, []byte("kettu-relay/1\n"+r.origin+"\n"+id+"\n"+nonce), signed) {
				r.t.Error("the sign-in does not verify")
			}
			if before := r.host; before != nil {
				go before.Close(4409, "")
			}
			r.host = conn
		}
		r.mu.Unlock()
		switch {
		case !takes:
			conn.Close(4401, "")
			return
		case kind == "sign-in":
			conn.Write(ctx, websocket.MessageText, []byte(`{"type":"ready"}`))
		}
	}
}

// tell sends the host that is signed in a message.
func (r *relayAt) tell(text string) {
	r.mu.Lock()
	host := r.host
	r.mu.Unlock()
	host.Write(context.Background(), websocket.MessageText, []byte(text))
}

// close ends the host's socket with a code.
func (r *relayAt) close(code int) {
	r.mu.Lock()
	host := r.host
	r.mu.Unlock()
	host.Close(websocket.StatusCode(code), "")
}

// device has a device come, and gives its end.
func (r *relayAt) device() *websocket.Conn {
	r.mu.Lock()
	r.last++
	token := fmt.Sprintf("the-token-of-device-%d", r.last)
	came := make(chan *websocket.Conn, 1)
	r.waiting[token] = came
	r.mu.Unlock()
	r.tell(`{"type":"incoming","token":"` + token + `"}`)
	return <-came
}

func (r *relayAt) set(change func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	change()
}

func (r *relayAt) tried() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.tries
}

func (r *relayAt) heard() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	said := r.said
	r.said = nil
	return said
}
