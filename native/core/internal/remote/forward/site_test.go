package forward

import (
	"net/netip"
	"strings"
	"testing"
)

func TestKnowsWhereAHostIs(t *testing.T) {
	for want, hosts := range map[site][]string{
		here: {
			"127.0.0.1", "::1", "localhost", "LOCALHOST", "localhost.", "sub.localhost", "127.0.0.2", "127.1", "0177.0.0.1",
			"0x7f000001", "0x7F.1", "2130706433", "017700000001", "::ffff:127.0.0.1", "::ffff:7f00:1", "0:0:0:0:0:0:0:1", "127.0.0.1.",
		},
		nearby: {
			"10.0.0.1", "192.168.1.50", "172.16.0.1", "172.31.255.255", "0xa.1", "::ffff:192.168.1.1", "fd00::1", "fc00::", "3232235777",
		},
		named: {"nas.local", "nas", "my_pc", "router.home.arpa", "example.com", "example.com.", "1.example", "0xg", "-1"},
		outside: {
			"169.254.169.254", "fe80::1", "::ffff:169.254.169.254", "100.100.100.200", "8.8.8.8", "2606:4700:4700::1111", "172.32.0.1",
			"224.0.0.1", "255.255.255.255", "ff02::1", "::127.0.0.1", "::ffff:0:127.0.0.1", "64:ff9b::127.0.0.1", "64:ff9b::10.0.0.1",
			"2002:7f00:1::", "x.onion", "1.0.0.127.in-addr.arpa", "x.invalid", "x.alt",
		},
		broken: {
			"", "0.0.0.0", "0", "0.0.0.1", "::", "::0", "0:0:0:0:0:0:0:0", "::ffff:0.0.0.0", "::ffff:0:0", "::0.0.0.2", "64:ff9b::0.0.0.1",
			"::ffff:0:0.0.0.0", "[::1]", " 127.0.0.1", "127.0.0.1\n",
			"fe80::1%en0", "::1%1", "::1%", "256.1.1.1", "1.2.3.4.5", "1.2.3.256", "08.1.1.1", "0x", "4294967296", "+1", "a..b", ".", "..", "a b",
			"a/b", "a:80", "ho\x00st", "bücher.example", strings.Repeat("a", 64), strings.Repeat("a.", 127) + "a", "example.1", ":::1",
		},
	} {
		for _, host := range hosts {
			if got, _ := siteOf(host); got != want {
				t.Errorf("%q is at %d, not %d", host, got, want)
			}
		}
	}
	if _, address := siteOf("0x7f.1"); address != netip.MustParseAddr("127.0.0.1") {
		t.Errorf("is %v", address)
	}
	if at, address := siteAt(netip.MustParseAddr("fe80::1%en0")); at != outside || address.Zone() != "" {
		t.Errorf("%v is at %d", address, at)
	}
}
