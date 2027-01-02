// Package pairing makes a device known to its host: by a code the owner shows, or by a request of a
// device of the same account.
package pairing

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/kettuai/kettu/native/core/internal/remote/protocol"
	"github.com/kettuai/kettu/native/core/internal/remote/relay"
)

// A code is made in the lowest version that can say it, so that as many devices as possible read it.
const (
	direct   = 1 // No relay.
	relayed  = 2 // The relays of the cloud, or one of the owner's alone.
	pinned   = 3 // The same, with the pin of the first one's certificate.
	besides  = 4 // The relays of the cloud, and one of the owner's.
	combined = 5 // Any relays, with their groups and their order.
)

const (
	pageURL = "https://kettu.sh/pair"

	maxAddresses = 16
	maxRelays    = 4
	maxOrder     = 8
	pinBytes     = 32

	byOrderFlag   = 1
	officialFlag  = 2
	communityFlag = 4

	officialSlot  = 0
	communitySlot = 1
	ownSlot       = 0x10
)

// Payload is what a code tells a device. It stands in a link's fragment, which no server sees.
type Payload struct {
	HostKey   [32]byte
	Secret    [32]byte
	Addresses []protocol.Address
	Relay     *relay.Place
}

// Link is the link a code is shown as.
func (p *Payload) Link() (string, error) {
	code, err := p.encode()
	return pageURL + "#" + code, err
}

// ReadLink reads a link; nil when it holds no code this version knows.
func ReadLink(link string) *Payload {
	code, ok := strings.CutPrefix(link, pageURL+"#")
	if !ok {
		return nil
	}
	return decode(code)
}

func (p *Payload) encode() (string, error) {
	version, place, err := byte(direct), []byte(nil), error(nil)
	if p.Relay != nil {
		if version, place, err = encodePlace(p.Relay); err != nil {
			return "", err
		}
	}
	code := slices.Concat([]byte{version}, p.HostKey[:], p.Secret[:], place)
	for _, address := range p.Addresses[:min(len(p.Addresses), maxAddresses)] {
		if !hostChars.MatchString(address.Host) || len(address.Host) > 253 {
			return "", fmt.Errorf("%q is not a host a pairing code can carry", address.Host)
		}
		if address.Port < 1 || address.Port > 65535 {
			return "", fmt.Errorf("%d is not a port", address.Port)
		}
		code = binary.BigEndian.AppendUint16(appendText(code, address.Host), uint16(address.Port))
	}
	return relay.Encode(code), nil
}

var hostChars = regexp.MustCompile(`^[A-Za-z0-9.:_-]+$`)

func appendText(code []byte, text string) []byte {
	return append(append(code, byte(len(text))), text...)
}

func encodePlace(place *relay.Place) (version byte, code []byte, err error) {
	id, ok := relay.IDBytes(place.ID)
	if !ok {
		return 0, nil, fmt.Errorf("%q is not a relay id", place.ID)
	}
	cloud := place.URLs[:min(len(place.URLs), maxRelays)]
	var owns []relay.Endpoint
	add := func(own relay.Endpoint) {
		same := func(kept relay.Endpoint) bool { return kept.URL == own.URL }
		if len(owns) < maxRelays && !slices.ContainsFunc(owns, same) {
			owns = append(owns, own)
		}
	}
	for _, own := range place.Owns {
		add(own)
	}
	if place.Own != nil {
		add(*place.Own)
	}
	for _, at := range slices.Concat(cloud, urls(owns)) {
		if relay.Origin(at) != at || len(at) > 255 {
			return 0, nil, fmt.Errorf("%q is not a relay origin", at)
		}
	}

	first := place.Own
	if first == nil && len(owns) > 0 {
		first = &owns[0]
	}
	appendCloud := func(code []byte) []byte {
		code = append(code, byte(len(cloud)))
		for _, at := range cloud {
			code = appendText(code, at)
		}
		return code
	}
	switch {
	case len(owns) > 1 || place.Policy != nil || place.Groups != nil:
		code = appendCloud(append(id, flags(place, len(cloud) > 0)))
		code = append(code, byte(len(owns)))
		for _, own := range owns {
			if code, err = appendOwn(code, own); err != nil {
				return 0, nil, err
			}
		}
		order := orderOf(place.Policy, owns)
		return combined, append(append(code, byte(len(order))), order...), nil
	case first != nil && (len(cloud) != 1 || cloud[0] != first.URL):
		code, err = appendOwn(appendCloud(id), *first)
		return besides, code, err
	}
	pin := place.Pin
	if pin == "" && first != nil {
		pin = first.Pin
	}
	code = appendCloud(id)
	if pin == "" {
		return relayed, code, nil
	}
	if len(cloud) == 0 {
		return 0, nil, errNotPinned
	}
	code, err = appendPin(code, cloud[0], pin)
	return pinned, code, err
}

func urls(owns []relay.Endpoint) (list []string) {
	for _, own := range owns {
		list = append(list, own.URL)
	}
	return list
}

var errNotPinned = errors.New("only an https relay is pinned, with 32 bytes")

func appendPin(code []byte, at, pin string) ([]byte, error) {
	b, ok := relay.Decode(pin)
	if !ok || len(b) != pinBytes || !strings.HasPrefix(at, "https:") {
		return nil, errNotPinned
	}
	return append(code, b...), nil
}

// appendOwn writes a relay of the owner: its origin, and whether its pin follows.
func appendOwn(code []byte, own relay.Endpoint) ([]byte, error) {
	code = appendText(code, own.URL)
	if own.Pin == "" {
		return append(code, 0), nil
	}
	return appendPin(append(code, 1), own.URL, own.Pin)
}

func flags(place *relay.Place, cloud bool) (flags byte) {
	if place.Policy == nil || place.Policy.Mode == relay.ByOrder {
		flags |= byOrderFlag
	}
	groups := place.Groups
	if groups == nil && cloud {
		groups = []relay.Group{relay.Community}
	}
	if slices.Contains(groups, relay.Official) {
		flags |= officialFlag
	}
	if slices.Contains(groups, relay.Community) {
		flags |= communityFlag
	}
	return flags
}

func orderOf(policy *relay.Policy, owns []relay.Endpoint) (order []byte) {
	if policy == nil {
		return nil
	}
	for _, slot := range policy.Order {
		token := byte(officialSlot)
		switch origin, own := strings.CutPrefix(slot, relay.OwnSlot); {
		case own:
			at := slices.Index(urls(owns), origin)
			if at < 0 {
				continue
			}
			token = ownSlot + byte(at)
		case slot == string(relay.Community):
			token = communitySlot
		case slot != string(relay.Official):
			continue
		}
		if len(order) < maxOrder && !slices.Contains(order, token) {
			order = append(order, token)
		}
	}
	return order
}

// reader takes a code apart. Once it was asked for more than there is, it stays failed.
type reader struct {
	rest   []byte
	failed bool
}

func (r *reader) take(n int) []byte {
	if n > len(r.rest) {
		r.failed, r.rest = true, nil
		return make([]byte, n)
	}
	part := r.rest[:n]
	r.rest = r.rest[n:]
	return part
}

func (r *reader) byte() byte { return r.take(1)[0] }

// count reads how many of something follow.
func (r *reader) count(most int) int {
	n := int(r.byte())
	if n > most {
		r.failed = true
		return 0
	}
	return n
}

func (r *reader) text() string {
	n := int(r.byte())
	r.failed = r.failed || n == 0
	return string(r.take(n))
}

func (r *reader) origin() string {
	at := r.text()
	r.failed = r.failed || relay.Origin(at) != at
	return at
}

func (r *reader) pin(at string) string {
	r.failed = r.failed || !strings.HasPrefix(at, "https:")
	return relay.Encode(r.take(pinBytes))
}

func (r *reader) own() relay.Endpoint {
	own := relay.Endpoint{URL: r.origin()}
	if r.count(1) == 1 {
		own.Pin = r.pin(own.URL)
	}
	return own
}

func decode(code string) *Payload {
	b, ok := relay.Decode(code)
	if !ok {
		return nil
	}
	r := reader{rest: b}
	version := r.byte()
	p := &Payload{HostKey: [32]byte(r.take(32)), Secret: [32]byte(r.take(32))}
	if version < direct || version > combined {
		return nil
	}
	if version > direct {
		p.Relay = r.place(version)
	}
	for !r.failed && len(r.rest) > 0 {
		address := protocol.Address{Host: r.text(), Port: int(binary.BigEndian.Uint16(r.take(2)))}
		if !hostChars.MatchString(address.Host) || address.Port == 0 || len(p.Addresses) == maxAddresses {
			return nil
		}
		p.Addresses = append(p.Addresses, address)
	}
	if r.failed {
		return nil
	}
	return p
}

func (r *reader) place(version byte) *relay.Place {
	place := &relay.Place{ID: relay.IDOf(r.take(16)), URLs: []string{}}
	flags := byte(0)
	if version == combined {
		flags = r.byte()
	}
	for range r.count(maxRelays) {
		place.URLs = append(place.URLs, r.origin())
	}
	switch version {
	case pinned:
		if len(place.URLs) == 0 {
			r.failed = true
			return nil
		}
		place.Pin = r.pin(place.URLs[0])
	case besides:
		own := r.own()
		place.Own = &own
	case combined:
		for range r.count(maxRelays) {
			place.Owns = append(place.Owns, r.own())
		}
		if len(place.Owns) > 0 {
			place.Own = &place.Owns[0]
		}
		place.Policy = &relay.Policy{Mode: relay.ByTime, Order: []string{}}
		if flags&byOrderFlag != 0 {
			place.Policy.Mode = relay.ByOrder
		}
		for range r.count(maxOrder) {
			slot := r.slot(place.Owns)
			r.failed = r.failed || slices.Contains(place.Policy.Order, slot)
			place.Policy.Order = append(place.Policy.Order, slot)
		}
		place.Groups = []relay.Group{}
		if flags&officialFlag != 0 {
			place.Groups = append(place.Groups, relay.Official)
		}
		if flags&communityFlag != 0 {
			place.Groups = append(place.Groups, relay.Community)
		}
		r.failed = r.failed || flags > byOrderFlag|officialFlag|communityFlag
	}
	return place
}

func (r *reader) slot(owns []relay.Endpoint) string {
	switch token := r.byte(); {
	case token == officialSlot:
		return string(relay.Official)
	case token == communitySlot:
		return string(relay.Community)
	case token >= ownSlot && int(token-ownSlot) < len(owns):
		return relay.OwnSlot + owns[token-ownSlot].URL
	}
	r.failed = true
	return ""
}

// Digits are the six digits both screens show for a handshake made with a code.
func Digits(handshake []byte) string { return sixDigits("kettu-link-pair-code/1", handshake) }

// AccountDigits are those for a request of a device of the account.
func AccountDigits(handshake, hostNonce, deviceNonce []byte) string {
	return sixDigits("kettu-pair-code/1", handshake, hostNonce, deviceNonce)
}

func sixDigits(context string, parts ...[]byte) string {
	h := sha256.New()
	h.Write([]byte(context))
	for _, part := range parts {
		h.Write(part)
	}
	return fmt.Sprintf("%06d", binary.BigEndian.Uint32(h.Sum(nil))%1_000_000)
}
