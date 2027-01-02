package reach

import (
	"crypto/sha256"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/coder/websocket"

	"github.com/kettuai/kettu/native/core/internal/remote/relay"
)

func TestPins(t *testing.T) {
	asked := 0
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked++
		switch r.URL.Path {
		case "/channel":
			if conn, err := websocket.Accept(w, r, nil); err == nil {
				conn.Close(websocket.StatusNormalClosure, "")
			}
		case "/away":
			http.Redirect(w, r, "https://elsewhere.test/", http.StatusFound)
		case "/long":
			io.WriteString(w, strings.Repeat("x", mostAnswer+1))
		default:
			io.WriteString(w, r.Method+" "+r.Header.Get("Authorization"))
		}
	}))
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.StartTLS()
	defer server.Close()
	sum := sha256.Sum256(server.Certificate().RawSubjectPublicKeyInfo)
	pin := relay.Encode(sum[:])
	sum[0]++
	other := relay.Encode(sum[:])
	n := &Net{}
	defer n.Rest()

	answer, err := n.Ask(t.Context(), "POST", server.URL, pin, "text", "Authorization", "Bearer token")
	if err != nil || string(answer.Body) != "POST Bearer token" {
		t.Errorf("got %v, %v", answer, err)
	}
	socket := "wss" + strings.TrimPrefix(server.URL, "https")
	if conn, err := n.Open(t.Context(), socket+"/channel", pin); err != nil {
		t.Error(err)
	} else {
		conn.CloseNow()
	}

	// Nothing is sent to one that shows another key, also not while the right one is connected.
	before := asked
	if _, err := n.Ask(t.Context(), "GET", server.URL, other, ""); !errors.Is(err, ErrPin) {
		t.Error("with another pin:", err)
	}
	if _, err := n.Open(t.Context(), socket+"/channel", other); !errors.Is(err, ErrPin) {
		t.Error("with another pin:", err)
	}
	if _, err := n.Ask(t.Context(), "GET", server.URL, "", ""); err == nil {
		t.Error("a certificate that nobody vouches for is taken")
	}
	if _, err := n.Ask(t.Context(), "GET", "http"+strings.TrimPrefix(server.URL, "https"), pin, ""); !errors.Is(err, errPlain) {
		t.Error("without TLS:", err)
	}
	if asked != before {
		t.Error("something was sent")
	}

	if answer, err := n.Ask(t.Context(), "GET", server.URL+"/away", pin, ""); err != nil || answer.Status != http.StatusFound {
		t.Errorf("a redirect gave %v, %v", answer, err)
	}
	if _, err := n.Ask(t.Context(), "GET", server.URL+"/long", pin, ""); !errors.Is(err, errTooLong) {
		t.Error("a long answer:", err)
	}
}
