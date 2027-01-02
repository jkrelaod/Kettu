// Package reach is how this computer gets to a relay. One with a name shows a certificate that the
// system trusts. One at an address shows the certificate whose key was pinned, and nothing else is
// asked of it: neither who signed it nor its name and dates.
package reach

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/kettuai/kettu/native/core/internal/remote/relay"
)

const (
	// mostAnswer is the longest answer read: a relay's are short.
	mostAnswer = 128 << 10
	// idleFor is how long a connection is kept for the next request.
	idleFor = 90 * time.Second
)

// ErrPin is for a server that shows another certificate than the pinned one. Nothing was sent to it.
var ErrPin = errors.New("the relay did not show the pinned certificate")

var (
	errPlain   = errors.New("a pinned relay is reached over TLS alone")
	errTooLong = errors.New("the relay's answer is too long")
)

// Net reaches relays.
type Net struct {
	// Dial opens connections; nil for the usual way.
	Dial func(ctx context.Context, network, address string) (net.Conn, error)

	mu sync.Mutex
	// clients are by the pin they check.
	clients map[string]*http.Client
}

func (n *Net) client(pin string) *http.Client {
	n.mu.Lock()
	defer n.mu.Unlock()
	if client := n.clients[pin]; client != nil {
		return client
	}
	dial := n.Dial
	if dial == nil {
		dial = (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	}
	// A relay is reached without a proxy, as it always was.
	transport := &http.Transport{DialContext: dial, TLSHandshakeTimeout: 15 * time.Second,
		IdleConnTimeout: idleFor, MaxIdleConnsPerHost: 2, Protocols: new(http.Protocols)}
	transport.Protocols.SetHTTP1(true)
	if pin != "" {
		transport.TLSClientConfig = &tls.Config{
			InsecureSkipVerify: true, // The pin alone vouches for the server.
			VerifyConnection: func(state tls.ConnectionState) error {
				if len(state.PeerCertificates) == 0 || !shows(state.PeerCertificates[0].RawSubjectPublicKeyInfo, pin) {
					return ErrPin
				}
				return nil
			},
		}
	}
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error {
		// A token is for the relay it was sent to.
		return http.ErrUseLastResponse
	}}
	if n.clients == nil {
		n.clients = map[string]*http.Client{}
	}
	n.clients[pin] = client
	return client
}

func shows(key []byte, pin string) bool {
	sum := sha256.Sum256(key)
	return subtle.ConstantTimeCompare([]byte(relay.Encode(sum[:])), []byte(pin)) == 1
}

// Open opens a relay's WebSocket. The context is for that alone.
func (n *Net) Open(ctx context.Context, url, pin string) (*websocket.Conn, error) {
	if pin != "" && !strings.HasPrefix(url, "wss:") {
		return nil, errPlain
	}
	conn, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPClient: n.client(pin)})
	return conn, err
}

// Answer is what a relay answered.
type Answer struct {
	Status int
	Header http.Header
	Body   []byte
}

// Ask sends a relay one request. The pairs are the names and values of headers.
func (n *Net) Ask(ctx context.Context, method, url, pin, body string, pairs ...string) (*Answer, error) {
	if pin != "" && !strings.HasPrefix(url, "https:") {
		return nil, errPlain
	}
	var send io.Reader
	if body != "" {
		send = strings.NewReader(body)
	}
	request, err := http.NewRequestWithContext(ctx, method, url, send)
	if err != nil {
		return nil, err
	}
	for i := 0; i+1 < len(pairs); i += 2 {
		request.Header.Set(pairs[i], pairs[i+1])
	}
	response, err := n.client(pin).Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	text, err := io.ReadAll(io.LimitReader(response.Body, mostAnswer+1))
	if err != nil {
		return nil, err
	}
	if len(text) > mostAnswer {
		return nil, errTooLong
	}
	return &Answer{response.StatusCode, response.Header, text}, nil
}

// Rest closes the connections that are kept for the next request.
func (n *Net) Rest() {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, client := range n.clients {
		client.CloseIdleConnections()
	}
}

// infoFor is how long a relay has to say what it is.
const infoFor = 15 * time.Second

// Info asks a relay what it is.
func (n *Net) Info(ctx context.Context, origin, pin string) (*relay.Info, error) {
	ctx, cancel := context.WithTimeout(ctx, infoFor)
	defer cancel()
	answer, err := n.Ask(ctx, "GET", origin+relay.InfoPath, pin, "")
	if err != nil {
		return nil, err
	}
	if answer.Status != http.StatusOK {
		return nil, fmt.Errorf("it answered %d", answer.Status)
	}
	info := relay.ReadInfo(answer.Body)
	if info == nil {
		return nil, errors.New("it is not a Kettu relay of this protocol")
	}
	return info, nil
}
