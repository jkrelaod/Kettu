package push

import (
	"crypto/ed25519"
	"encoding/json/v2"
	"iter"
	"time"

	"github.com/kettuai/kettu/native/core/internal/js"
	"github.com/kettuai/kettu/native/core/internal/remote/relay"
)

// Path is where the gateway takes a push.
const Path = "/v1/push"

// Push is one push as the gateway hands it to Apple. It sees nothing of what it says.
type Push struct {
	Type       string `json:"type"`
	Event      string `json:"event,omitzero"`
	Sealed     string `json:"sealed"`
	Attributes string `json:"attributes,omitzero"`
	// Collapse replaces an earlier notification of the same tag.
	Collapse string `json:"collapse,omitzero"`
	// TTL and StaleAfter are in seconds: how long Apple keeps a notification for a phone that is
	// offline, and when a card says that it may be out of date.
	TTL        int64 `json:"ttl,omitzero"`
	StaleAfter int64 `json:"staleAfter,omitzero"`
}

// Alert is a notification. It is nil when nothing of it fits in a push.
func (h *Host) Alert(to Reader, e Event, subject string, at int64, keep time.Duration) *Push {
	tag := Tag(to.Key, h.ID, subject)
	sealed := h.sealed(to.Key, e.alert(to.Details), tag, at)
	return whole(&Push{Type: "alert", Sealed: sealed, Collapse: tag, TTL: int64(keep / time.Second)})
}

// Withdrawal takes a notification away again.
func (h *Host) Withdrawal(to Reader, e Event, subject string, at int64) *Push {
	sealed := h.sealed(to.Key, only(e), Tag(to.Key, h.ID, subject), at)
	return whole(&Push{Type: "background", Sealed: sealed})
}

// Card starts a card, updates it or ends it, as action says.
func (h *Host) Card(to Reader, e Event, subject, action string, at int64, stale time.Duration) *Push {
	tag := Tag(to.Card, h.ID, subject)
	p := &Push{Type: "liveactivity", Event: action, StaleAfter: int64(stale / time.Second)}
	if action == "end" {
		p.Sealed = h.sealed(to.Card, only(e), tag, at)
		return whole(p)
	}
	p.Sealed = h.sealed(to.Card, e.card(to.Details, to.Rows), tag, at)
	if action == "start" {
		if p.Attributes = h.sealed(to.Card, only(Event{Kind: card}), tag, at); p.Attributes == "" {
			return nil
		}
	}
	return whole(p)
}

func whole(p *Push) *Push {
	if p.Sealed == "" {
		return nil
	}
	return p
}

func only(e Event) iter.Seq[Event] { return func(yield func(Event) bool) { yield(e) } }

// Request is a push to one of Apple's tokens on its way to the gateway at origin: the body, and the
// names and values of its headers. The host signs the body for that gateway, and the account's access
// token says on whose behalf it is sent.
func (h *Host) Request(origin, access, token, environment string, p *Push) (body string, headers []string) {
	body = js.Stringify(struct {
		Time        int64  `json:"time"`
		Token       string `json:"token"`
		Environment string `json:"environment"`
		Push        *Push  `json:"push"`
	}{time.Now().UnixMilli(), token, environment, p})
	return body, h.headers(origin, access, body)
}

func (h *Host) headers(origin, access, body string) []string {
	signed := ed25519.Sign(h.Key, []byte("kettu-push-request/1\n"+origin+"\n"+h.ID+"\n"+body))
	return []string{
		"Authorization", "Bearer " + access,
		"Content-Type", "application/json",
		"Kettu-Host-Key", relay.Encode(h.Key.Public().(ed25519.PublicKey)),
		"Kettu-Signature", relay.Encode(signed),
	}
}

// Refusal is why the gateway did not take a push, "" when it gives no reason that is known.
func Refusal(answer []byte) string {
	var said struct {
		Error js.Value `json:"error"`
	}
	if json.Unmarshal(answer, &said, js.Lenient) != nil {
		return ""
	}
	switch reason, _ := said.Error.String(); reason {
	case "malformed", "unauthorized", SignedOut, Unregistered, "too_big", "too_many", "apns", "unavailable":
		return reason
	}
	return ""
}

const (
	// SignedOut is for an access token that is not one of a signed-in account.
	SignedOut = "signed_out"
	// Unregistered is for a token that Apple no longer takes.
	Unregistered = "unregistered"
)
