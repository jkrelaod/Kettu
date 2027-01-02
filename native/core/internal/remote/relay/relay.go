// Package relay is the language of a Kettu relay: how a host is named there, signs in and is told of
// devices. From then on a relay passes binary messages on unchanged.
package relay

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

const (
	// MaxMessage is the longest message a relay passes; a longer one closes the socket.
	MaxMessage = 64 << 10
	// MaxRegions is the most relays taken from one list.
	MaxRegions = 8

	idBytes = 16
)

// Group is the kind of a relay in the cloud.
type Group string

const (
	Official  Group = "official"
	Community Group = "community"
)

// Policy is how a host's devices choose among its relays. A slot of the order is a group, or
// "own:" and the origin of a relay the owner runs.
type Policy struct {
	Mode  string   `json:"mode"`
	Order []string `json:"order"`
}

const (
	// ByOrder takes the first relay of the order that answers.
	ByOrder = "priority"
	// ByTime takes the relay that answers first.
	ByTime = "auto"
	// OwnSlot starts the slot of a relay the owner runs.
	OwnSlot = "own:"
)

// Endpoint is a relay the owner runs. The pin of its certificate alone vouches for it, when there is
// one.
type Endpoint struct {
	ID   string `json:"id,omitzero"`
	Name string `json:"name,omitzero"`
	URL  string `json:"url"`
	Pin  string `json:"pin,omitzero"`
}

// Place is where a host is found: its id and its relays' origins, in order. Relays of the owner
// stand apart from those of the cloud, so that an account's token never reaches one.
type Place struct {
	ID   string   `json:"id"`
	URLs []string `json:"urls"`
	// Pin is that of the first relay's certificate.
	Pin string `json:"pin,omitzero"`
	// Own repeats the first of Owns for devices that know only one.
	Own    *Endpoint  `json:"own,omitzero"`
	Owns   []Endpoint `json:"owns,omitempty"`
	Groups []Group    `json:"groups,omitzero"`
	Policy *Policy    `json:"policy,omitzero"`
}

// Encode writes bytes as the relay's messages and the pairing codes carry them.
func Encode(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// Decode reads what Encode wrote.
func Decode(text string) ([]byte, bool) {
	if strings.ContainsAny(text, "\r\n") { // Which the library skips.
		return nil, false
	}
	b, err := base64.RawURLEncoding.DecodeString(text)
	return b, err == nil
}

var (
	letters = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)
	hostID  = regexp.MustCompile(`^[a-z2-7]{26}$`)
)

// HostID is the id of the host with this Ed25519 key.
func HostID(key ed25519.PublicKey) string {
	sum := sha256.Sum256(key)
	return IDOf(sum[:idBytes])
}

// IDOf writes the 16 bytes of an id.
func IDOf(b []byte) string { return letters.EncodeToString(b) }

// IsHostID tells whether text is written like an id.
func IsHostID(text string) bool { return hostID.MatchString(text) }

// IDBytes are the 16 bytes an id stands for.
func IDBytes(id string) ([]byte, bool) {
	if !IsHostID(id) {
		return nil, false
	}
	b, err := letters.DecodeString(id)
	// The last letter's spare bits are zero in an id a host made.
	return b, err == nil && IDOf(b) == id
}

// Origin is the http or https origin of a URL, written as browsers write it; "" when it has none or
// names a user.
func Origin(text string) string {
	u, err := url.Parse(text)
	if err != nil || u.User != nil || u.Opaque != "" || (u.Scheme != "https" && u.Scheme != "http") {
		return ""
	}
	host := hostOf(u)
	if host == "" {
		return ""
	}
	if port := u.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil {
			return ""
		}
		if (u.Scheme == "https" && n != 443) || (u.Scheme == "http" && n != 80) {
			host += ":" + strconv.FormatUint(n, 10)
		}
	}
	return u.Scheme + "://" + host
}

var hostName = regexp.MustCompile(`^[a-z0-9._-]+$`)

func hostOf(u *url.URL) string {
	name := strings.ToLower(u.Hostname())
	if strings.HasPrefix(u.Host, "[") {
		ip, err := netip.ParseAddr(name)
		if err != nil || ip.Zone() != "" {
			return ""
		}
		if b := ip.As16(); ip.Is4In6() {
			hex := func(hi, lo byte) string { return strconv.FormatUint(uint64(hi)<<8|uint64(lo), 16) }
			return "[::ffff:" + hex(b[12], b[13]) + ":" + hex(b[14], b[15]) + "]"
		}
		return "[" + ip.String() + "]"
	}
	if !hostName.MatchString(name) {
		return ""
	}
	// A name that ends in a number is an address, and read in no other form than the usual one.
	last := name[strings.LastIndexByte(strings.TrimSuffix(name, "."), '.')+1:]
	if last[0] >= '0' && last[0] <= '9' && strings.Trim(last, "0123456789.") == "" {
		if _, err := netip.ParseAddr(name); err != nil {
			return ""
		}
	}
	return name
}

// Trusted tells whether the account's token may go to a relay that a list, a code or a host named:
// to the main one, or one under the same domain.
func Trusted(origin, main string) bool {
	relay, err := url.Parse(origin)
	ours, err2 := url.Parse(main)
	if err != nil || err2 != nil || relay.Scheme != ours.Scheme {
		return false
	}
	if relay.Host == ours.Host {
		return true
	}
	_, domain, _ := strings.Cut(ours.Hostname(), ".")
	// A name of its own, such as localhost, or an address vouches for no other.
	if !strings.Contains(domain, ".") || strings.Trim(ours.Hostname(), "0123456789.") == "" {
		return false
	}
	return strings.HasSuffix(relay.Hostname(), "."+domain)
}

// SocketURL is where a relay's WebSocket of this path is.
func SocketURL(origin, path string) string { return "ws" + strings.TrimPrefix(origin, "http") + path }

const (
	InfoPath    = "/v1"
	RegionsPath = "/v1/regions"
	PingPath    = "/v1/ping"
	ReportsPath = "/v1/reports"
)

// HostPath is the path of a host's own socket, and AcceptPath that of the one it opens for a device.
func HostPath(id string) string          { return "/v1/hosts/" + id }
func AcceptPath(id, token string) string { return HostPath(id) + "/accept/" + token }

// Refusal is why a relay closed a socket; "" when the code says no reason of a relay.
func Refusal(code int) string {
	switch code {
	case 4400:
		return "malformed"
	case 4401:
		return "unauthorized"
	case 4403:
		return "forbidden"
	case 4404:
		return "offline"
	case 4408:
		return "timeout"
	case 4409:
		return "replaced"
	case 1009:
		return "too_big"
	case 4429:
		return "too_many"
	}
	return ""
}

// signInText is what a host signs: for one relay, one host and one challenge.
func signInText(origin, id, nonce string) []byte {
	return bytes.Join([][]byte{[]byte("kettu-relay/1"), []byte(origin), []byte(id), []byte(nonce)}, []byte("\n"))
}
