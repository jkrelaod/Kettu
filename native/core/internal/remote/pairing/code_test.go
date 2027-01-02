package pairing

import (
	"encoding/hex"
	"reflect"
	"testing"

	"github.com/kettuai/kettu/native/core/internal/remote/protocol"
	"github.com/kettuai/kettu/native/core/internal/remote/relay"
	"github.com/kettuai/kettu/native/core/internal/remote/vectors"
)

type said struct {
	Version   byte
	Addresses []protocol.Address
	Relay     *relay.Place
}

func TestCodes(t *testing.T) {
	var all struct {
		HostKey, Secret vectors.Hex
		Codes           []struct {
			Name, Code    string
			Payload, Read said
		}
		Invalid      []struct{ Name, Code string }
		Verification []struct {
			Hash vectors.Hex
			Code string
		}
	}
	vectors.Read(t, "pairing", &all)
	for _, c := range all.Codes {
		t.Run(c.Name, func(t *testing.T) {
			payload := func(s said) *Payload {
				p := &Payload{[32]byte(all.HostKey), [32]byte(all.Secret), s.Addresses, s.Relay}
				if len(p.Addresses) == 0 {
					p.Addresses = nil
				}
				return p
			}
			link, err := payload(c.Payload).Link()
			if want := "https://kettu.sh/pair#" + c.Code; err != nil || link != want {
				t.Fatalf("%s %v, want %s", link, err, want)
			}
			if got, want := ReadLink(link), payload(c.Read); !reflect.DeepEqual(got, want) {
				t.Errorf("read as %+v %+v, want %+v %+v", got, got.Relay, want, want.Relay)
			}
			if b, _ := relay.Decode(c.Code); b[0] != c.Read.Version {
				t.Errorf("version %d", b[0])
			}
		})
	}
	for _, c := range all.Invalid {
		if got := decode(c.Code); got != nil {
			t.Errorf("%s: %+v", c.Name, got)
		}
	}
	if ReadLink("https://kettu.sh.example.com/pair#"+all.Codes[0].Code) != nil {
		t.Error("a link of another site")
	}
	for _, c := range all.Verification {
		if got := Digits(c.Hash); got != c.Code {
			t.Errorf("%s: %s, want %s", hex.EncodeToString(c.Hash), got, c.Code)
		}
	}
}

// Every code cut short or with a byte of it changed is read or refused, and never more than that.
func TestBrokenCodes(t *testing.T) {
	var all struct{ Codes []struct{ Code string } }
	vectors.Read(t, "pairing", &all)
	for _, c := range all.Codes {
		whole, _ := relay.Decode(c.Code)
		for at := range whole {
			decode(relay.Encode(whole[:at]))
			for _, b := range []byte{0, 1, 0x10, 0xff} {
				broken := append([]byte{}, whole...)
				broken[at] = b
				decode(relay.Encode(broken))
			}
		}
	}
}

func TestUnwritable(t *testing.T) {
	const id = "eh7ddx5bksrgcytl7bkai36se4"
	pin := relay.Encode(make([]byte, 32))
	for name, p := range map[string]*Payload{
		"no id":                 {Relay: &relay.Place{ID: "short"}},
		"no origin":             {Relay: &relay.Place{ID: id, URLs: []string{"https://relay.example.com/"}}},
		"a pin without https":   {Relay: &relay.Place{ID: id, URLs: []string{"http://relay.example.com"}, Pin: pin}},
		"a pin of nothing":      {Relay: &relay.Place{ID: id, Pin: pin}},
		"a short pin":           {Relay: &relay.Place{ID: id, URLs: []string{"https://relay.example.com"}, Pin: pin[4:]}},
		"an own relay's origin": {Relay: &relay.Place{ID: id, Own: &relay.Endpoint{URL: "relay.example.com"}}},
		"a zone":                {Addresses: []protocol.Address{{Host: "fe80::1%en0", Port: 1}}},
		"no port":               {Addresses: []protocol.Address{{Host: "a", Port: 0}}},
	} {
		if link, err := p.Link(); err == nil {
			t.Errorf("%s: %s", name, link)
		}
	}
}

func TestAccountDigits(t *testing.T) {
	var all struct {
		Single []struct{ Hash, HostNonce, DeviceNonce, Code string }
	}
	vectors.Read(t, "pair-code", &all)
	for _, c := range all.Single {
		hash, _ := relay.Decode(c.Hash)
		host, _ := relay.Decode(c.HostNonce)
		device, _ := relay.Decode(c.DeviceNonce)
		if got := AccountDigits(hash, host, device); got != c.Code {
			t.Errorf("%s, want %s", got, c.Code)
		}
	}
}
