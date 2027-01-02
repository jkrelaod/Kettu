package forward

import (
	"net/netip"
	"regexp"
	"strconv"
	"strings"
)

// site is where a host is, seen from this computer.
type site int

const (
	broken  site = iota // It is no host, or one that stands for any.
	here                // This computer, by its loopback.
	nearby              // The private network it is in.
	named               // It is a name, whose addresses have to be looked up.
	outside             // Anywhere else, where no device is led.
)

var (
	label = regexp.MustCompile(`^[a-z0-9_-]{1,63}$`)
	// number is a label that only an address ends with.
	number = regexp.MustCompile(`^(?:[0-9]+|0x[0-9a-f]*)$`)
	// embedding are the addresses of IPv6 with one of IPv4 inside that nobody should use any more, or
	// that a gateway translates. They would lead past the rules for the other.
	embedding = []netip.Prefix{
		netip.MustParsePrefix("::/96"), netip.MustParsePrefix("::ffff:0:0:0/96"), netip.MustParsePrefix("64:ff9b::/96"),
	}
)

// siteOf reads a host as a device names it, and its address when it is one. Addresses of IPv4 are read
// in all the ways that systems do, such as 127.1 and 0x7f000001.
func siteOf(host string) (site, netip.Addr) {
	if host == "" || len(host) > 253 || strings.ContainsFunc(host, func(r rune) bool { return r <= ' ' || r == 0x7f }) ||
		strings.ContainsAny(host, "[]%") {
		return broken, netip.Addr{}
	}
	host = strings.ToLower(host)
	if strings.Contains(host, ":") {
		address, err := netip.ParseAddr(host)
		if err != nil {
			return broken, netip.Addr{}
		}
		return siteAt(address)
	}
	if len(host) > 1 && strings.HasSuffix(host, ".") && !strings.HasSuffix(host, "..") {
		host = host[:len(host)-1]
	}
	if address, ok := ipv4(host); ok {
		return siteAt(address)
	}
	labels := strings.Split(host, ".")
	for _, part := range labels {
		if !label.MatchString(part) {
			return broken, netip.Addr{}
		}
	}
	switch last := labels[len(labels)-1]; {
	case number.MatchString(last):
		return broken, netip.Addr{}
	case last == "localhost":
		return here, netip.Addr{}
	case host == "home.arpa" || strings.HasSuffix(host, ".home.arpa"):
	case last == "arpa" || last == "onion" || last == "invalid" || last == "alt":
		return outside, netip.Addr{}
	}
	return named, netip.Addr{}
}

// siteAt is where an address is, and the address in its short form.
func siteAt(address netip.Addr) (site, netip.Addr) {
	address = address.WithZone("").Unmap()
	switch {
	case address.Is4() && address.As4()[0] == 0 || address.IsUnspecified():
		return broken, address
	case address.IsLoopback():
		return here, address
	case address.IsPrivate():
		return nearby, address
	}
	for _, prefix := range embedding {
		if prefix.Contains(address) && address.As16()[12] == 0 {
			return broken, address
		}
	}
	return outside, address
}

// ipv4 reads one to four numbers, of which the last stands for all bytes that are left.
func ipv4(text string) (netip.Addr, bool) {
	parts := strings.Split(text, ".")
	if len(parts) > 4 {
		return netip.Addr{}, false
	}
	var bytes [4]byte
	for i, part := range parts {
		n, ok := partOf(part)
		if i < len(parts)-1 {
			if !ok || n > 255 {
				return netip.Addr{}, false
			}
			bytes[i] = byte(n)
			continue
		}
		if !ok || n >= 1<<(8*(4-i)) {
			return netip.Addr{}, false
		}
		for at := 3; at >= i; at-- {
			bytes[at] = byte(n)
			n >>= 8
		}
	}
	return netip.AddrFrom4(bytes), true
}

func partOf(text string) (uint64, bool) {
	base := 10
	if digits, ok := strings.CutPrefix(text, "0x"); ok {
		text, base = digits, 16
	} else if len(text) > 1 && text[0] == '0' {
		base = 8
	}
	n, err := strconv.ParseUint(text, base, 32)
	return n, err == nil && text[0] != '+'
}
