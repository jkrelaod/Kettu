package direct

import (
	"net"
	"net/netip"
	"regexp"
	"slices"
	"strings"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/protocol"
)

const (
	// mostFound keeps the welcome short on a computer with many networks, as those of containers.
	mostFound = 16
	// mostOwn is how many addresses the owner may add, and mostPicked how many may be picked to listen on.
	mostOwn    = 10
	mostPicked = 16
)

// Interface is a network of this computer.
type Interface struct {
	Name string
	// Loopback is for the one that leads nowhere else.
	Loopback  bool
	Addresses []netip.Addr
}

// Interfaces are those that are up.
func Interfaces() ([]Interface, error) {
	all, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	var found []Interface
	for _, one := range all {
		if one.Flags&net.FlagUp == 0 || one.Flags&net.FlagRunning == 0 {
			continue
		}
		list, err := one.Addrs()
		if err != nil {
			continue // It is gone by now.
		}
		i := Interface{Name: one.Name, Loopback: one.Flags&net.FlagLoopback != 0}
		for _, entry := range list {
			if network, ok := entry.(*net.IPNet); ok {
				if address, ok := netip.AddrFromSlice(network.IP); ok {
					i.Addresses = append(i.Addresses, address.Unmap())
				}
			}
		}
		if len(i.Addresses) > 0 {
			found = append(found, i)
		}
	}
	return found, nil
}

var (
	// vpn are utun on macOS, tun, wg, zt and tailscale0 on Linux, and the name of the VPN on Windows.
	vpn = regexp.MustCompile(`(?i)^(utun|tun|tap|wg|zt|ppp|ipsec)|tailscale|wireguard|zerotier|openvpn`)
	// bridge are those to containers and virtual machines, which no device reaches. The case counts:
	// vEthernet of Hyper-V may have the computer's own network.
	bridge = regexp.MustCompile(`^(docker|br-|virbr|veth|vmnet|vboxnet)|^bridge\d+$`)

	// fake is the range that proxy tools give their TUN interfaces, and shared that of Tailscale.
	fake   = netip.MustParsePrefix("198.18.0.0/15")
	shared = netip.MustParsePrefix("100.64.0.0/10")
	zero   = netip.MustParsePrefix("0.0.0.0/8")
	// beyond are the IPv4 addresses that name no one computer.
	beyond = netip.MustParsePrefix("224.0.0.0/3")
)

// reached tells whether another device can reach an address at all.
func reached(address netip.Addr) bool {
	return !(address.IsUnspecified() || address.IsLoopback() || address.IsLinkLocalUnicast() || address.IsMulticast() ||
		fake.Contains(address) || zero.Contains(address) || beyond.Contains(address))
}

// find is where devices on the same networks reach the port.
func find(interfaces []Interface, port int) (found []protocol.Address) {
	for _, i := range interfaces {
		if i.Loopback || bridge.MatchString(i.Name) {
			continue
		}
		for _, address := range i.Addresses {
			if reached(address) && (address.IsPrivate() || shared.Contains(address) || vpn.MatchString(i.Name)) {
				found = append(found, protocol.Address{Host: address.String(), Port: port})
			}
		}
	}
	found = once(found)
	return found[:min(len(found), mostFound)]
}

// once leaves each address out that was there before. The case of a name does not count.
func once(addresses []protocol.Address) []protocol.Address {
	seen := map[protocol.Address]bool{}
	kept := addresses[:0:0]
	for _, address := range addresses {
		key := protocol.Address{Host: strings.ToLower(address.Host), Port: address.Port}
		if !seen[key] {
			seen[key] = true
			kept = append(kept, address)
		}
	}
	return kept
}

// Target is what the owner picked to listen on: an interface, maybe with the addresses of one family
// alone, or one address.
type Target struct {
	Interface string
	// Family is "", ipv4 or ipv6.
	Family  string
	Address netip.Addr
}

// String is the target as the owner types it.
func (t Target) String() string {
	switch {
	case t.Address.IsValid():
		return t.Address.String()
	case t.Family != "":
		return t.Interface + "/" + t.Family
	}
	return t.Interface
}

// listens tells whether one address alone can be listened on. Those that stand for all of them may not
// be picked, nor those that mean nothing without their interface.
func listens(address netip.Addr) bool {
	return address.IsValid() && address.Zone() == "" && !address.Is4In6() && !address.IsUnspecified() &&
		!address.IsMulticast() && !zero.Contains(address) && !beyond.Contains(address) &&
		!(address.Is6() && address.IsLinkLocalUnicast())
}

// choose is where to listen for what the owner picked, which is only ever an address that an interface has
// now, and the targets that have none.
func choose(targets []Target, interfaces []Interface) (chosen []netip.Addr, missing []Target) {
	for _, target := range targets {
		found := false
		for _, i := range interfaces {
			for _, address := range i.Addresses {
				family := "ipv6"
				if address.Is4() {
					family = "ipv4"
				}
				picked := address == target.Address ||
					!target.Address.IsValid() && i.Name == target.Interface && (target.Family == "" || target.Family == family)
				if !picked || !listens(address) {
					continue
				}
				found = true
				if !slices.Contains(chosen, address) {
					chosen = append(chosen, address)
				}
			}
		}
		if !found {
			missing = append(missing, target)
		}
	}
	return chosen, missing
}

// unheard tells whether an address the owner added is surely this port at an address that nothing listens
// on. Any other may lead here from outside, which only the owner knows.
func unheard(own protocol.Address, interfaces []Interface, on []netip.Addr, port int) bool {
	if own.Port != port {
		return false
	}
	if strings.EqualFold(own.Host, "localhost") {
		return !slices.ContainsFunc(on, func(a netip.Addr) bool {
			return a == netip.IPv6Loopback() || a == netip.AddrFrom4([4]byte{127, 0, 0, 1})
		})
	}
	address, err := netip.ParseAddr(own.Host)
	if err != nil || slices.Contains(on, address) {
		return false
	}
	return address.IsLoopback() || slices.ContainsFunc(interfaces, func(i Interface) bool { return slices.Contains(i.Addresses, address) })
}

// Settings are what the owner set.
type Settings struct {
	Enabled bool
	Port    int
	// Web is for browsers, which get the web client.
	Web bool
	// Own are addresses the owner added, as of a port that is forwarded here.
	Own []protocol.Address
	// Picked are where to listen when that is not Everywhere, which may be nowhere.
	Everywhere bool
	Picked     []Target
}

// ReadSettings reads them as the app keeps them. What is no target is left out, and a pick that cannot be
// read at all is of nothing: a damaged limit may not open every address.
func ReadSettings(value js.Value) (s Settings) {
	fields := value.Object()
	port, ok := fields["port"].SafeInteger()
	if !fields["enabled"].IsTrue() || !ok || port < 0 || port > 65535 {
		return Settings{}
	}
	s.Enabled, s.Port, s.Web = true, int(port), fields["web"].IsTrue()
	for _, entry := range fields["addresses"].Array() {
		own := entry.Object()
		host, _ := own["host"].String()
		port, ok := own["port"].SafeInteger()
		if len(s.Own) < mostOwn && isHost(host) && ok && port >= 1 && port <= 65535 {
			s.Own = append(s.Own, protocol.Address{Host: host, Port: int(port)})
		}
	}
	listen := fields["listen"]
	s.Everywhere = !listen.Exists() || listen.IsNull()
	for _, entry := range listen.Array() {
		if target, ok := readTarget(entry); ok && len(s.Picked) < mostPicked && !slices.Contains(s.Picked, target) {
			s.Picked = append(s.Picked, target)
		}
	}
	return s
}

var unnamed = regexp.MustCompile(`[\x00-\x1f\x7f/,]`)

func readTarget(value js.Value) (t Target, ok bool) {
	fields := value.Object()
	for name := range fields {
		if name != "interface" && name != "family" && name != "address" {
			return t, false
		}
	}
	if fields.Has("address") {
		text, _ := fields["address"].String()
		t.Address, _ = netip.ParseAddr(text)
		return t, listens(t.Address) && len(fields) == 1
	}
	t.Interface, _ = fields["interface"].String()
	t.Family, _ = fields["family"].String()
	return t, t.Interface != "" && js.Len(t.Interface) <= 256 && js.Trim(t.Interface) == t.Interface && !unnamed.MatchString(t.Interface) &&
		(!fields.Has("family") || t.Family == "ipv4" || t.Family == "ipv6")
}

var label = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)

// isHost tells whether text is an IP address, or a name such as studio.example.ts.net.
func isHost(text string) bool {
	if address, err := netip.ParseAddr(text); err == nil {
		return address.Zone() == ""
	}
	labels := strings.Split(text, ".")
	// A name that ends in a number would be taken for an address, as 10.1 is.
	return strings.Trim(labels[len(labels)-1], "0123456789") != "" && len(text) <= 253 && !slices.ContainsFunc(labels, func(l string) bool { return !label.MatchString(l) })
}
