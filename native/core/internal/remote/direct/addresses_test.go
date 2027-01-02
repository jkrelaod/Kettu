package direct

import (
	"encoding/json/v2"
	"net/netip"
	"reflect"
	"testing"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/protocol"
)

func network(name string, addresses ...string) Interface {
	i := Interface{Name: name, Loopback: name == "lo0"}
	for _, address := range addresses {
		i.Addresses = append(i.Addresses, netip.MustParseAddr(address))
	}
	return i
}

func TestFindsWhatOthersReach(t *testing.T) {
	found := find([]Interface{
		network("lo0", "127.0.0.1", "::1"),
		network("en0", "192.168.1.5", "fe80::1", "fd00::5", "203.0.113.9", "2001:db8::9"),
		network("utun4", "100.101.102.103", "198.18.0.1", "203.0.113.10"),
		network("docker0", "172.17.0.1"),
		network("bridge100", "192.168.64.1"),
		network("bridge0", "192.168.1.5"),
		network("vEthernet (WiFi)", "10.0.0.7"),
	}, 47100)
	want := []string{"192.168.1.5", "fd00::5", "100.101.102.103", "203.0.113.10", "10.0.0.7"}
	var got []string
	for _, address := range found {
		got = append(got, address.Host)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("finds %q", got)
	}
}

func TestListensOnlyWherePicked(t *testing.T) {
	networks := []Interface{network("en0", "192.168.1.5", "fe80::1", "fd00::5"), network("lo0", "127.0.0.1", "::1")}
	for _, test := range []struct {
		target Target
		on     []string
	}{
		{Target{Interface: "en0"}, []string{"192.168.1.5", "fd00::5"}},
		{Target{Interface: "en0", Family: "ipv6"}, []string{"fd00::5"}},
		{Target{Interface: "en1"}, nil},
		{Target{Address: netip.MustParseAddr("192.168.1.5")}, []string{"192.168.1.5"}},
		{Target{Address: netip.MustParseAddr("192.168.1.6")}, nil},
	} {
		chosen, missing := choose([]Target{test.target}, networks)
		var on []string
		for _, address := range chosen {
			on = append(on, address.String())
		}
		if !reflect.DeepEqual(on, test.on) || (len(missing) == 1) != (test.on == nil) {
			t.Errorf("%v listens on %q, misses %v", test.target, on, missing)
		}
	}
	on := []netip.Addr{netip.MustParseAddr("192.168.1.5")}
	for host, want := range map[string]bool{
		"192.168.1.5": false, "fd00::5": true, "localhost": true, "127.0.0.1": true, "studio.example.net": false, "203.0.113.1": false,
	} {
		if got := unheard(protocol.Address{Host: host, Port: 5}, networks, on, 5); got != want {
			t.Errorf("%s leads nowhere: %v", host, got)
		}
		if unheard(protocol.Address{Host: host, Port: 6}, networks, on, 5) {
			t.Errorf("%s with another port leads nowhere", host)
		}
	}
}

func TestReadsSettings(t *testing.T) {
	for text, want := range map[string]Settings{
		`null`: {}, `{"enabled":false,"port":5}`: {}, `{"enabled":true,"port":65536}`: {}, `{"enabled":1,"port":5}`: {},
		`{"enabled":true,"port":0,"web":true}`: {Enabled: true, Web: true, Everywhere: true},
		`{"enabled":true,"port":5,"listen":null,"addresses":[{"host":"a.example","port":80},{"host":"10.1","port":80},{"host":"b","port":0},{"host":"fe80::1%en0","port":1},{"host":"-a","port":1}]}`: {
			Enabled: true, Port: 5, Everywhere: true, Own: []protocol.Address{{Host: "a.example", Port: 80}}},
		// Nothing that is damaged opens every address.
		`{"enabled":true,"port":5,"listen":"all"}`: {Enabled: true, Port: 5},
		`{"enabled":true,"port":5,"listen":[{"address":"0.0.0.0"},{"address":"::"},{"address":"224.0.0.1"},{"address":"fe80::1"},{"address":"::ffff:10.0.0.1"},{"interface":" en0"},{"interface":"a/b"},{"interface":"en0","family":"both"},{"interface":"en0","more":1},{"address":"10.0.0.1","interface":"en0"}]}`: {
			Enabled: true, Port: 5},
		`{"enabled":true,"port":5,"listen":[{"interface":"en0"},{"interface":"en0","family":"ipv4"},{"address":"10.0.0.1"},{"interface":"en0"}]}`: {
			Enabled: true, Port: 5, Picked: []Target{{Interface: "en0"}, {Interface: "en0", Family: "ipv4"}, {Address: netip.MustParseAddr("10.0.0.1")}}},
	} {
		if got := ReadSettings(js.Value(text)); !reflect.DeepEqual(got, want) {
			said, _ := json.Marshal(got)
			t.Errorf("%s gives %s", text, said)
		}
	}
}
