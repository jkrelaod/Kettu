package relay

import (
	"crypto/ed25519"
	"regexp"
	"strings"

	"github.com/kettuai/kettu/native/core/internal/js"
)

// The features a relay may have.
const (
	HostsFeature     = "hosts"      // It lists an account's hosts to its devices.
	AccessKeyFeature = "access-key" // The owner runs it, and hosts sign in with its key.
	WebFeature       = "web"        // It serves the web client.
	RegionsFeature   = "regions"    // It signs a list of its regions.
	TokensFeature    = "relay-tokens"
	ReportsFeature   = "reports" // It takes the report of a day's round trips.
)

// Ping is the text a socket sends to be answered with Pong.
const (
	Ping = "ping"
	Pong = "pong"
)

// What a relay tells a host.
const (
	Challenge = "challenge" // Sign this nonce.
	Ready     = "ready"     // The host is signed in.
	Incoming  = "incoming"  // A device waits at the accept path of this token.
	Replaced  = "replaced"  // The same host signed in somewhere else.
	Drain     = "drain"     // The relay is being emptied; the host goes elsewhere.
)

var oneTime = regexp.MustCompile(`^[A-Za-z0-9_-]{16,128}$`)

// ReadToHost reads what a relay sent a host. The value is a challenge's nonce or an incoming
// device's token. The kind is "" for a text that is none.
func ReadToHost(text []byte) (kind, value string) {
	if len(text) > MaxMessage {
		return "", ""
	}
	v, err := js.Parse(text)
	if err != nil {
		return "", ""
	}
	message := v.Object()
	switch kind, _ = message["type"].String(); kind {
	case Challenge:
		value, _ = message["nonce"].String()
	case Incoming:
		value, _ = message["token"].String()
	case Ready, Replaced, Drain:
		return kind, ""
	default:
		return "", ""
	}
	if !oneTime.MatchString(value) {
		return "", ""
	}
	return kind, value
}

func written(message any) []byte { return []byte(js.Stringify(message)) }

// SignIn answers the challenge of the relay at origin.
func SignIn(key ed25519.PrivateKey, origin, nonce, token string) []byte {
	public := key.Public().(ed25519.PublicKey)
	return written(struct {
		Type      string `json:"type"`
		PublicKey string `json:"publicKey"`
		Signature string `json:"signature"`
		Token     string `json:"token"`
	}{"sign-in", Encode(public), Encode(ed25519.Sign(key, signInText(origin, HostID(public), nonce))), token})
}

// NewToken gives a relay the token that follows the one the host signed in with.
func NewToken(token string) []byte {
	return written(struct {
		Type  string `json:"type"`
		Token string `json:"token"`
	}{"token", token})
}

// Profile is how a relay lists a host to the devices of its account.
type Profile struct {
	Key      string `json:"key"`
	Name     string `json:"name"`
	Platform string `json:"platform"`
}

// SetProfile lists the host, or takes it off the list with nil.
func SetProfile(profile *Profile) []byte {
	return written(struct {
		Type    string   `json:"type"`
		Profile *Profile `json:"profile"`
	}{"profile", profile})
}

const maxProfileName = 64

var platform = regexp.MustCompile(`^[a-z0-9_-]{1,32}$`)

// ProfileOf is the profile of the host with this key, its name cut to what one may be; nil when
// nothing is left of it.
func ProfileOf(key []byte, name, system string) *Profile {
	if len(key) != 32 || !platform.MatchString(system) {
		return nil
	}
	name = js.Trim(strings.Map(func(r rune) rune {
		if r < ' ' || (r >= 0x7f && r <= 0x9f) {
			return -1
		}
		return r
	}, name))
	for at, r := range name {
		if js.Len(name[:at])+js.Len(string(r)) > maxProfileName {
			name = name[:at]
			break
		}
	}
	if name = js.Trim(name); name == "" {
		return nil
	}
	return &Profile{Encode(key), name, system}
}

// Region is one of the relays the main one lists.
type Region struct {
	ID    string            `json:"id"`
	URL   string            `json:"url"`
	Name  string            `json:"name,omitzero"`
	Names map[string]string `json:"names,omitempty"`
	// Pin is that of the certificate of a region at an address.
	Pin string `json:"pin,omitzero"`
	// Bulk tells that the region is for much data.
	Bulk  bool  `json:"bulk,omitzero"`
	Group Group `json:"group,omitzero"`
}

// Info is what a relay says of itself.
type Info struct {
	Regions  []Region
	Features []string
	// Version is the program's, which a relay the owner runs says.
	Version string
}

var (
	regionID = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
	version  = regexp.MustCompile(`^[0-9A-Za-z.+-]{1,32}$`)
)

// ReadInfo reads a relay's answer at InfoPath; nil when it is no Kettu relay of this protocol.
func ReadInfo(text []byte) *Info {
	v, err := js.Parse(text)
	if err != nil {
		return nil
	}
	said := v.Object()
	name, _ := said["relay"].String()
	protocol, _ := said["protocol"].Number()
	regions := said["regions"]
	if name != "kettu" || protocol != 1 || (regions.Exists() && !regions.IsArray()) {
		return nil
	}
	info := &Info{}
	for _, entry := range head(regions.Array(), MaxRegions) {
		region := entry.Object()
		id, _ := region["id"].String()
		at, _ := region["url"].String()
		if at = Origin(at); regionID.MatchString(id) && at != "" {
			info.Regions = append(info.Regions, Region{ID: id, URL: at})
		}
	}
	for _, entry := range head(said["features"].Array(), 16) {
		if feature, _ := entry.String(); feature != "" && len(feature) <= 32 {
			info.Features = append(info.Features, feature)
		}
	}
	if said, _ := said["version"].String(); version.MatchString(said) {
		info.Version = said
	}
	return info
}

func head[T any](list []T, most int) []T { return list[:min(len(list), most)] }

// List is the relays to use, the main one first and then each other region under its domain.
func List(main string, regions []Region) []Region {
	main = Origin(main)
	if main == "" {
		return nil
	}
	list := []Region{{ID: "main", URL: main}}
next:
	for _, region := range regions {
		if region.URL == main {
			if list[0].ID == "main" {
				list[0].ID = region.ID
			}
			continue
		}
		for _, kept := range list {
			if kept.URL == region.URL {
				continue next
			}
		}
		if Trusted(region.URL, main) && len(list) < MaxRegions {
			list = append(list, region)
		}
	}
	return list
}

// tokenSaid reads what a relay token says without checking who signed it, as its host does with its
// own.
func tokenSaid(token string) js.Object {
	token, ours := strings.CutPrefix(token, "kr1.")
	said, signature, whole := strings.Cut(token, ".")
	if !ours || !whole || said == "" || len(said) > 1024 || signature == "" || strings.Contains(signature, ".") {
		return nil
	}
	text, _ := Decode(said)
	v, err := js.Parse(text)
	if err != nil {
		return nil
	}
	return v.Object()
}

var family = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// TokenFamily is the id of the sign-in a relay token belongs to, or "".
func TokenFamily(token string) string {
	id, _ := tokenSaid(token)["f"].String()
	if !family.MatchString(id) {
		return ""
	}
	return id
}

// TokenGroups are the groups of relays a token opens; nil when it does not say.
func TokenGroups(token string) (groups []Group) {
	for _, entry := range tokenSaid(token)["g"].Array() {
		group, _ := entry.String()
		if g := Group(group); g == Official || g == Community {
			if len(groups) == 0 || groups[0] != g && len(groups) < 2 {
				groups = append(groups, g)
			}
		}
	}
	return groups
}
