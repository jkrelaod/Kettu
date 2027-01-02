// Package regions decides which relays a host signs in to beside the main one. The main relay signs a
// list of them for where this computer is, and each of the host's devices says which are close to it.
package regions

import (
	"crypto/ed25519"
	"maps"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/relay"
)

const (
	// signedAs is what a signature covers before the payload.
	signedAs = "kettu-regions/1\n"

	mostPayload = 64 << 10
	mostListed  = 48
	mostSTUN    = 8
	mostNames   = 16
	mostName    = 64
	// mostWait is the longest round trip or penalty one may name, in milliseconds.
	mostWait = 60_000
)

// builtIn are the keys a list may be signed with, the current and the next one.
var builtIn = map[string]string{
	"r1": "KzQciiotgrhYBuE9ORd809wCrytrmi_fp-zqZkpjS90",
	"r2": "IhKnOcq-e_NDb-mUBQywPg89-eHA5YXBAjwo4M06kIA",
}

// ours is the project's own relay, for which only the built-in keys count.
const ours = "relay.kettu.sh"

var keyID = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,15}$`)

// Keys are those that a list of the relay at main may be signed with. A relay for development brings
// more of them, written as id=key with commas between.
func Keys(main, more string) map[string]ed25519.PublicKey {
	texts := maps.Clone(builtIn)
	if at, err := url.Parse(main); err == nil && at.Hostname() != "" && strings.TrimSuffix(strings.ToLower(at.Hostname()), ".") != ours {
		for pair := range strings.SplitSeq(more, ",") {
			if id, key, _ := strings.Cut(js.Trim(pair), "="); keyID.MatchString(id) {
				if key, _, _ = strings.Cut(key, "="); isKey(key) {
					texts[id] = key
				}
			}
		}
	}
	keys := make(map[string]ed25519.PublicKey, len(texts))
	for id, text := range texts {
		keys[id], _ = relay.Decode(text)
	}
	return keys
}

// isKey tells whether text is 32 bytes, as a public key is and the pin of a certificate.
func isKey(text string) bool {
	key, ok := relay.Decode(text)
	return ok && len(key) == ed25519.PublicKeySize
}

// Signed is a list as the main relay gives it, and as host and device pass it on.
type Signed struct {
	// Key is the id of the key it is signed with.
	Key       string `json:"key"`
	Payload   string `json:"payload"`
	Signature string `json:"signature"`
}

var base64url = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// readSigned reads a list that nobody has verified yet.
func readSigned(value js.Value) (signed Signed, ok bool) {
	fields := value.Object()
	signed.Key, _ = fields["key"].String()
	signed.Payload, _ = fields["payload"].String()
	signed.Signature, _ = fields["signature"].String()
	return signed, keyID.MatchString(signed.Key) && len(signed.Payload) <= mostPayload &&
		base64url.MatchString(signed.Payload) && base64url.MatchString(signed.Signature)
}

// Region is one of a list.
type Region struct {
	relay.Region
	// Country is its code of two letters, or "".
	Country string
	// Probe is for one that is only timed.
	Probe bool
	// Penalty is how busy it is, in milliseconds to add to its round trip.
	Penalty int64
}

// List is what the main relay says to a client at one place.
type List struct {
	Serial int64
	// Country is where the main relay took the client to be, or "".
	Country string
	Regions []Region
	// STUN are servers that tell a computer its address, as host:port.
	STUN []string
}

// verify is the list when it is signed with one of the keys; nil when it is not, or is none.
func (s Signed) verify(main string, keys map[string]ed25519.PublicKey) *List {
	key := keys[s.Key]
	signature, ok := relay.Decode(s.Signature)
	payload, ok2 := relay.Decode(s.Payload)
	if key == nil || !ok || !ok2 || !ed25519.Verify(key, []byte(signedAs+s.Payload), signature) || !utf8.Valid(payload) {
		return nil
	}
	v, err := js.Parse(payload)
	if err != nil {
		return nil
	}
	return readList(v, main)
}

var (
	country  = regexp.MustCompile(`^[A-Z]{2}$`)
	regionID = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
	locale   = regexp.MustCompile(`^[a-z]{2,3}(?:-[A-Za-z0-9]{2,8}){0,2}$`)
	stun     = regexp.MustCompile(`^(?:[a-z0-9.-]{1,253}|\[[0-9a-fA-F:.]{2,45}\]):(\d{1,5})$`)
)

func count(v js.Value, most int64) (int64, bool) {
	n, ok := v.SafeInteger()
	return n, ok && n >= 0 && n <= most
}

// readList reads the payload of a list. A region that is not written as it should be is left out.
func readList(value js.Value, main string) *List {
	fields := value.Object()
	version, _ := fields["v"].Number()
	serial, ok := count(fields["serial"], js.MaxSafe)
	_, issued := count(fields["issuedAt"], js.MaxSafe)
	if version != 1 || !ok || !issued || !fields["regions"].IsArray() {
		return nil
	}
	list := &List{Serial: serial}
	if place, _ := fields.Object("place")["country"].String(); country.MatchString(place) {
		list.Country = place
	}
next:
	for _, entry := range head(fields["regions"].Array(), mostListed) {
		region, ok := readRegion(entry, main)
		if !ok {
			continue
		}
		for _, other := range list.Regions {
			if other.ID == region.ID || other.URL == region.URL {
				continue next
			}
		}
		list.Regions = append(list.Regions, region)
	}
	for _, entry := range head(fields["stun"].Array(), mostSTUN) {
		text, _ := entry.String()
		if parts := stun.FindStringSubmatch(text); parts != nil {
			if port, err := strconv.ParseUint(parts[1], 10, 16); err == nil && port > 0 {
				list.STUN = append(list.STUN, text)
			}
		}
	}
	return list
}

func head[T any](list []T, most int) []T { return list[:min(len(list), most)] }

// isName tells whether text can be shown as the name of a region.
func isName(text string) bool {
	return text != "" && js.Len(text) <= mostName && !strings.ContainsFunc(text, func(r rune) bool {
		return r < ' ' || (r >= 0x7f && r <= 0x9f)
	})
}

func readRegion(value js.Value, main string) (region Region, ok bool) {
	fields := value.Object()
	// Of each that a list may leave out, ok tells whether it did, or wrote it as it should be.
	optional := func(name string, good bool) bool { return good || !fields.Has(name) }
	region.ID, _ = fields["id"].String()
	region.Name, _ = fields["name"].String()
	region.Country, _ = fields["country"].String()
	region.Pin, _ = fields["pin"].String()
	region.Bulk = fields["bulk"].IsTrue()
	region.Penalty, ok = count(fields["penaltyMs"], mostWait)
	state, _ := fields["state"].String()
	region.Probe = state == "probe"
	if group, _ := fields["group"].String(); group == string(relay.Official) || group == string(relay.Community) {
		region.Group = relay.Group(group)
	}
	if !regionID.MatchString(region.ID) || !isName(region.Name) || (!region.Probe && state != "active") ||
		!optional("country", country.MatchString(region.Country)) || !optional("pin", isKey(region.Pin)) ||
		!optional("bulk", fields["bulk"].IsBool()) || !optional("group", fields["group"].IsString()) ||
		!optional("penaltyMs", ok) {
		return region, false
	}
	if fields.Has("names") {
		if region.Names, ok = readNames(fields["names"]); !ok {
			return region, false
		}
	}
	text, _ := fields["url"].String()
	region.URL = originOf(text, region.Pin, main)
	return region, region.URL != ""
}

func readNames(value js.Value) (names map[string]string, ok bool) {
	fields := value.Object()
	if fields == nil || len(fields) > mostNames {
		return nil, false
	}
	for language, entry := range fields {
		name, _ := entry.String()
		if !locale.MatchString(language) || !isName(name) {
			return nil, false
		}
		if names == nil {
			names = map[string]string{}
		}
		names[language] = name
	}
	return names, true
}

// originOf is where a region is, or "" when it may not be used. With a pin it is at an address and names
// its port. Without one it is under the domain of the main relay.
func originOf(text, pin, main string) string {
	origin := relay.Origin(text)
	if origin == "" {
		return ""
	}
	if pin == "" {
		if !relay.Trusted(origin, main) {
			return ""
		}
		return origin
	}
	at, err := url.Parse(origin)
	if err != nil || at.Scheme != "https" || at.Port() == "" || !isAddress(at.Host, at.Hostname()) {
		return ""
	}
	return origin
}

func isAddress(host, name string) bool {
	// An origin writes an address in one way only, and a name never like one.
	return strings.HasPrefix(host, "[") || (strings.Trim(name, "0123456789.") == "" && !strings.HasSuffix(name, "."))
}
