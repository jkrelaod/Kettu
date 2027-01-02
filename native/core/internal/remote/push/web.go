package push

import (
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"regexp"
	"strings"
	"time"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/relay"
)

const (
	// maxPayload is the longest payload of a browser's push: the 4096 bytes every push service takes,
	// less the head of the encryption, its tag and the mark of its last record.
	maxPayload = 4096 - headSize - 16 - 1
	// headSize is a salt, the size of a record, the length of a key and that key.
	headSize = 16 + 4 + 1 + 65
	// recordSize is what the head names, of which there is one.
	recordSize = 4096

	maxEndpoint = 2048
	maxSecrets  = 512

	// contact is who runs this, for the push services.
	contact = "https://kettu.sh"
	// vapidFor is how long a token for a push service is good.
	vapidFor = 12 * time.Hour
)

// services are the push services of the browsers. Pushes go to these alone, so that a subscription
// cannot point the host at any other address.
var services = []string{
	"fcm.googleapis.com", "android.googleapis.com", "push.services.mozilla.com", "web.push.apple.com", "notify.windows.com",
}

// Subscription is what a browser subscribed to, with its keys in base64url. It hands it to every host it
// is paired with, along with the key pair that it subscribed with.
type Subscription struct {
	Endpoint      string
	p256dh, vapid string
	auth, private []byte
}

// Kept is a subscription as it is stored: what is secret in it is sealed.
type Kept struct {
	Endpoint string `json:"endpoint"`
	P256dh   string `json:"p256dh"`
	VapidKey string `json:"vapidKey"`
	Sealed   string `json:"sealed"`
}

func bytesOf(text string, size int) []byte {
	if b, ok := relay.Decode(text); ok && len(b) == size {
		return b
	}
	return nil
}

func public(text string) *ecdh.PublicKey {
	key, err := ecdh.P256().NewPublicKey(bytesOf(text, 65))
	if err != nil {
		return nil
	}
	return key
}

func isPublic(text string) bool {
	key := bytesOf(text, 65)
	return key != nil && key[0] == 4
}

// serviceOf is the origin of a push service that an endpoint is at, or "".
func serviceOf(endpoint string) string {
	origin := relay.Origin(endpoint)
	host, secure := strings.CutPrefix(origin, "https://")
	for _, service := range services {
		if secure && len(endpoint) <= maxEndpoint && (host == service || strings.HasSuffix(host, "."+service)) {
			return origin
		}
	}
	return ""
}

func readSubscription(value js.Value) *Subscription {
	said := value.Object()
	pair := said["vapid"].Object()
	s := &Subscription{}
	s.Endpoint, _ = said["endpoint"].String()
	s.p256dh, _ = said["p256dh"].String()
	s.vapid, _ = pair["publicKey"].String()
	auth, _ := said["auth"].String()
	private, _ := pair["privateKey"].String()
	s.auth, s.private = bytesOf(auth, 16), bytesOf(private, 32)
	if serviceOf(s.Endpoint) == "" || !isPublic(s.p256dh) || !isPublic(s.vapid) || s.auth == nil || s.private == nil {
		return nil
	}
	return s
}

// Usable tells whether the keys are ones: a point of the curve, and a pair.
func (s *Subscription) Usable() bool {
	private, err := ecdh.P256().NewPrivateKey(s.private)
	vapid := public(s.vapid)
	return public(s.p256dh) != nil && err == nil && vapid != nil && private.PublicKey().Equal(vapid)
}

var sealedText = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

func readKept(value js.Value) *Kept {
	said := value.Object()
	k := &Kept{}
	k.Endpoint, _ = said["endpoint"].String()
	k.P256dh, _ = said["p256dh"].String()
	k.VapidKey, _ = said["vapidKey"].String()
	k.Sealed, _ = said["sealed"].String()
	if serviceOf(k.Endpoint) == "" || !isPublic(k.P256dh) || !isPublic(k.VapidKey) || len(k.Sealed) > maxSecrets ||
		!sealedText.MatchString(k.Sealed) {
		return nil
	}
	return k
}

// Safe seals what is secret in the subscriptions that are stored.
type Safe struct{ key []byte }

// NewSafe makes the safe's key from the private key that paired devices know this host by.
func NewSafe(identity []byte) *Safe {
	key, err := hkdf.Key(sha256.New, identity, nil, "kettu-web-push-store/1", 32)
	if err != nil {
		panic(err)
	}
	return &Safe{key}
}

// Keep seals a subscription for this device alone.
func (s *Safe) Keep(device string, given *Subscription) *Kept {
	nonce := make([]byte, 12)
	rand.Read(nonce)
	secrets := js.Stringify(map[string]string{"auth": relay.Encode(given.auth), "key": relay.Encode(given.private)})
	return &Kept{
		Endpoint: given.Endpoint, P256dh: given.p256dh, VapidKey: given.vapid,
		Sealed: relay.Encode(gcm(s.key).Seal(nonce, nonce, []byte(secrets), []byte(device+"\n"+given.Endpoint))),
	}
}

// open gives the two secrets, or nil when they are not for this device.
func (s *Safe) open(device string, kept *Kept) (auth, private []byte) {
	sealed, _ := relay.Decode(kept.Sealed)
	if len(sealed) <= 12+16 {
		return nil, nil
	}
	text, err := gcm(s.key).Open(nil, sealed[:12], sealed[12:], []byte(device+"\n"+kept.Endpoint))
	if err != nil {
		return nil, nil
	}
	said := js.ParseObject(text)
	first, _ := said["auth"].String()
	second, _ := said["key"].String()
	auth, private = bytesOf(first, 16), bytesOf(second, 32)
	if auth == nil || private == nil {
		return nil, nil
	}
	return auth, private
}

// WebRequest is a notification on its way to a browser's push service.
type WebRequest struct {
	URL     string
	Body    string
	Headers []string
}

// Opens tells whether the secrets of a stored subscription can be read.
func (s *Safe) Opens(device string, kept *Kept) bool {
	auth, _ := s.open(device, kept)
	return auth != nil && public(kept.P256dh) != nil
}

// Web makes a notification for a browser. It is nil when nothing of it fits in a push. The browser is
// shown only what a host signed that it is paired with.
func (h *Host) Web(safe *Safe, device string, key []byte, kept *Kept, e Event, subject string, details bool) *WebRequest {
	browser := public(kept.P256dh)
	auth, private := safe.open(device, kept)
	if browser == nil || auth == nil {
		return nil
	}
	tag := Tag(key, h.ID, subject)
	text := h.payload(browser, e, tag, time.Now().UnixMilli(), details)
	once, err := ecdh.P256().GenerateKey(rand.Reader)
	if text == nil || err != nil {
		return nil
	}
	salt := make([]byte, 16)
	rand.Read(salt)
	body, err := encrypt(text, browser, auth, once, salt)
	if err != nil {
		return nil
	}
	access := vapid(kept, private)
	if access == "" {
		return nil
	}
	urgency := "normal"
	if e.Kind == Permission || e.Kind == DeviceRequest {
		urgency = "high"
	}
	return &WebRequest{kept.Endpoint, string(body), []string{
		"Authorization", access,
		"Content-Encoding", "aes128gcm",
		"Content-Type", "application/octet-stream",
		"TTL", "86400",
		// A newer push of the same subject takes the place of this one while it waits at the service.
		"Topic", tag,
		"Urgency", urgency,
	}}
}

// payload is the content, signed for this browser, as text: Chrome passes nothing else on.
func (h *Host) payload(browser *ecdh.PublicKey, e Event, tag string, at int64, details bool) []byte {
	const head = 2 + 86 + 1
	text := h.written(e.browser(details), tag, at, maxPayload-head)
	if text == nil {
		return nil
	}
	signed := append(append([]byte("kettu-web-push/1\n"), browser.Bytes()...), text...)
	return append([]byte("1."+relay.Encode(ed25519.Sign(h.Key, signed))+"."), text...)
}

// encrypt encrypts a push to a subscription, as RFC 8291 says, in the one record of RFC 8188.
func encrypt(text []byte, browser *ecdh.PublicKey, auth []byte, once *ecdh.PrivateKey, salt []byte) ([]byte, error) {
	shared, err := once.ECDH(browser)
	if err != nil {
		return nil, err
	}
	mine := once.PublicKey().Bytes()
	secret, err := hkdf.Key(sha256.New, shared, auth, "WebPush: info\x00"+string(browser.Bytes())+string(mine), 32)
	if err != nil {
		return nil, err
	}
	key, err := hkdf.Key(sha256.New, secret, salt, "Content-Encoding: aes128gcm\x00", 16)
	if err != nil {
		return nil, err
	}
	nonce, err := hkdf.Key(sha256.New, secret, salt, "Content-Encoding: nonce\x00", 12)
	if err != nil {
		return nil, err
	}
	body := make([]byte, 0, headSize+len(text)+1+16)
	body = append(body, salt...)
	body = binary.BigEndian.AppendUint32(body, recordSize)
	body = append(append(body, byte(len(mine))), mine...)
	head := len(body)
	body = append(append(body, text...), 2) // The mark of the last record.
	return gcm(key).Seal(body[:head], nonce, body[head:], nil), nil
}

// vapid is what tells a push service, as RFC 8292 says, that the browser subscribed with this key.
func vapid(kept *Kept, private []byte) string {
	key, err := ecdsa.ParseRawPrivateKey(elliptic.P256(), private)
	if err != nil {
		return ""
	}
	said := relay.Encode([]byte(`{"typ":"JWT","alg":"ES256"}`)) + "." + relay.Encode([]byte(js.Stringify(struct {
		For     string `json:"aud"`
		Expires int64  `json:"exp"`
		Subject string `json:"sub"`
	}{serviceOf(kept.Endpoint), time.Now().Add(vapidFor).Unix(), contact})))
	sum := sha256.Sum256([]byte(said))
	r, s, err := ecdsa.Sign(rand.Reader, key, sum[:])
	if err != nil {
		return ""
	}
	signature := make([]byte, 64)
	r.FillBytes(signature[:32])
	s.FillBytes(signature[32:])
	return "vapid t=" + said + "." + relay.Encode(signature) + ", k=" + kept.VapidKey
}
