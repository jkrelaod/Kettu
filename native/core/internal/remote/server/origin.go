package server

import (
	"net/netip"

	"github.com/kettuai/kettu/native/core/internal/remote/relay"
)

// Via is the way a connection came.
type Via string

const (
	Nearby         Via = "lan-direct"
	Direct         Via = "direct"
	SSH            Via = "ssh"
	P2P            Via = "p2p"
	OwnRelay       Via = "own-relay"
	OfficialRelay  Via = "official-relay"
	CommunityRelay Via = "community-relay"
	MainRelay      Via = "main-relay"
)

// Path is the way of a connection, with the origin of the relay it came through.
type Path struct {
	Via   Via    `json:"via"`
	Relay string `json:"relay,omitzero"`
}

// Origin is where a connection comes from, as whoever took it knows. Nothing else here knows better.
type Origin struct {
	Path
	// Address is the other side's, kept only when nobody outside the host's networks can reach it.
	Address string
}

func (p Path) relayed() bool {
	switch p.Via {
	case OwnRelay, OfficialRelay, CommunityRelay, MainRelay:
		return true
	}
	return false
}

// carriesScreen tells whether this computer's screen may go this way, which costs a shared relay too
// much.
func (p Path) carriesScreen() bool { return p.Via != CommunityRelay && p.Via != MainRelay }

// short is the way as the hosts behind a session know it.
func (p Path) short() string {
	switch {
	case p.Via == P2P:
		return "p2p"
	case p.relayed():
		return "relay"
	}
	return "direct"
}

// known is the origin without what may not be kept of it.
func (o Origin) known() Origin {
	if o.Relay = relay.Origin(o.Relay); !o.relayed() {
		o.Relay = ""
	}
	address := ""
	if o.Via == Nearby || o.Via == Direct {
		address = privateAddress(o.Address)
	}
	o.Address = address
	return o
}

// shared is the range that providers and VPNs such as Tailscale use.
var shared = netip.MustParsePrefix("100.64.0.0/10")

func privateAddress(text string) string {
	address, err := netip.ParseAddr(text)
	if err != nil {
		return ""
	}
	address = address.Unmap().WithZone("")
	if address.IsPrivate() || address.IsLoopback() || address.IsLinkLocalUnicast() || shared.Contains(address) {
		return address.String()
	}
	return ""
}
