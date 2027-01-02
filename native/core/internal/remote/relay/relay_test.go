package relay

import (
	"crypto/ed25519"
	"reflect"
	"strings"
	"testing"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/vectors"
)

func TestVectors(t *testing.T) {
	var all struct {
		Key                         struct{ Seed, PublicKey, ID string }
		SignIn                      struct{ Origin, Nonce, Text string }
		Paths                       struct{ Info, Host, Connect, Accept string }
		Closes                      map[int]string
		HostMessages, RelayMessages struct{ Valid, Invalid []string }
		Info                        struct {
			Answer js.Value
			List   []Region
		}
		OwnRelay struct{ Info js.Value }
	}
	vectors.Read(t, "relay", &all)
	equal := func(what string, got, want any) {
		t.Helper()
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %v, want %v", what, got, want)
		}
	}

	seed, _ := Decode(all.Key.Seed)
	key := ed25519.NewKeyFromSeed(seed)
	public := key.Public().(ed25519.PublicKey)
	id := HostID(public)
	equal("key", Encode(public), all.Key.PublicKey)
	equal("id", id, all.Key.ID)
	b, ok := IDBytes(id)
	equal("id read", ok && IDOf(b) == id, true)
	equal("signed", string(signInText(all.SignIn.Origin, id, all.SignIn.Nonce)), all.SignIn.Text)
	equal("info path", InfoPath, all.Paths.Info)
	equal("host path", HostPath(id), all.Paths.Host)
	equal("accept path", AcceptPath(id, all.SignIn.Nonce), all.Paths.Accept)
	for code, reason := range all.Closes {
		equal("close", Refusal(code), reason)
	}
	equal("a close of no relay", Refusal(1000), "")

	list := make([]byte, 32)
	for i := range list {
		list[i] = 1
	}
	equal("what a host says", []string{
		string(SignIn(key, all.SignIn.Origin, all.SignIn.Nonce, "access-token")),
		string(NewToken("another-access-token")),
		string(SetProfile(ProfileOf(list, "Studio", "darwin"))),
		string(SetProfile(ProfileOf(list, " 工作\u0007室 Mac ", "darwin"))),
		string(SetProfile(nil)),
	}, all.HostMessages.Valid)
	for _, text := range all.RelayMessages.Valid {
		message := js.ParseObject([]byte(text))
		kind, _ := message["type"].String()
		value, _ := js.Value(message.First("nonce", "token")).String()
		gotKind, gotValue := ReadToHost([]byte(text))
		equal(text, []string{gotKind, gotValue}, []string{kind, value})
	}
	for _, text := range append(all.RelayMessages.Invalid, "", "{", "[]", strings.Repeat(" ", MaxMessage)+`{"type":"ready"}`) {
		kind, _ := ReadToHost([]byte(text))
		equal(text, kind, "")
	}

	info := ReadInfo(all.Info.Answer)
	equal("features", info.Features, []string{HostsFeature})
	equal("relays", List("https://relay.kettu.sh", info.Regions), all.Info.List)
	own := ReadInfo(all.OwnRelay.Info)
	equal("own relay", own, &Info{Features: []string{AccessKeyFeature, "drain"}, Version: "dev"})
	equal("another protocol", ReadInfo([]byte(`{"relay":"kettu","protocol":2,"regions":[]}`)), (*Info)(nil))
}

func TestOrigin(t *testing.T) {
	for text, want := range map[string]string{
		"https://Relay.Kettu.sh/v1?x#y":      "https://relay.kettu.sh",
		"https://relay.kettu.sh:443":         "https://relay.kettu.sh",
		"http://localhost:08798/":            "http://localhost:8798",
		"https://203.0.113.7:7443":           "https://203.0.113.7:7443",
		"https://[2001:DB8:0:0::1]:7443":     "https://[2001:db8::1]:7443",
		"http://[::ffff:192.168.1.8]":        "http://[::ffff:c0a8:108]",
		"https://10.1":                       "",
		"https://010.0.0.1":                  "",
		"https://user@relay.kettu.sh":        "",
		"https://relay.kettu.sh:65536":       "",
		"https://[fe80::1%25en0]":            "",
		"https://":                           "",
		"ftp://relay.kettu.sh":               "",
		"relay.kettu.sh":                     "",
		"https://relay.kettu.sh\n.evil.test": "",
		"https://a b":                        "",
	} {
		if got := Origin(text); got != want {
			t.Errorf("%q: %q, want %q", text, got, want)
		}
	}
}

func TestTrusted(t *testing.T) {
	const main = "https://relay.kettu.sh"
	for _, c := range []struct {
		origin, main string
		want         bool
	}{
		{main, main, true},
		{"https://hk.relay.kettu.sh", main, true},
		{"https://relay-hk.kettu.sh", main, true},
		{"http://relay.kettu.sh", main, false},
		{"https://kettu.sh.example.com", main, false},
		{"https://evilkettu.sh", main, false},
		{"http://localhost:8798", "http://localhost:8798", true},
		{"http://evil.localhost:8798", "http://localhost:8798", false},
		{"https://9.0.0.1", "https://8.0.0.1", false},
	} {
		if got := Trusted(c.origin, c.main); got != c.want {
			t.Errorf("%s under %s: %v", c.origin, c.main, got)
		}
	}
}

func TestProfile(t *testing.T) {
	key := make([]byte, 32)
	// Two halves of a character are never torn apart, as counted in JavaScript's letters.
	if p := ProfileOf(key, strings.Repeat("x", 63)+"🦊", "linux"); p.Name != strings.Repeat("x", 63) {
		t.Error(p.Name)
	}
	if ProfileOf(key, "\u0000 ", "linux") != nil || ProfileOf(key, "a", "Linux") != nil || ProfileOf(key[1:], "a", "linux") != nil {
		t.Error("a profile of nothing")
	}
}

func TestToken(t *testing.T) {
	token := "kr1." + Encode([]byte(`{"f":"fam_1","g":["community","x","official","community"]}`)) + ".c2ln"
	if got := TokenFamily(token); got != "fam_1" {
		t.Error(got)
	}
	if got := TokenGroups(token); !reflect.DeepEqual(got, []Group{Community, Official}) {
		t.Error(got)
	}
	for _, token := range []string{"", "kr1.", "kr1.e30", "kr1.e30.", "kr1.e30.a.b", "kr2.e30.a", "kr1.!.a", "kr1.W10.a"} {
		if TokenFamily(token) != "" || TokenGroups(token) != nil {
			t.Error(token)
		}
	}
}
