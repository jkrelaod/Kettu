package push

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json/v2"
	"iter"

	"github.com/kettuai/kettu/native/core/internal/remote/relay"
)

const (
	// maxSealed is the longest envelope a request carries, in base64url.
	maxSealed = 3000
	// sealing is what an envelope has beside its content: the version, a public key, a signature and
	// the cipher's tag.
	sealing = 1 + 32 + ed25519.SignatureSize + 16

	sealVersion = 1
)

// Host is who notifies.
type Host struct {
	ID   string
	Name string
	Key  ed25519.PrivateKey
}

// Reader is the device that is notified.
type Reader struct {
	// Key is the device's X25519 key, and Card the one its cards are sealed to.
	Key, Card []byte
	// Details and Rows are what it may be told.
	Details, Rows bool
}

// letter is the content of an envelope.
type letter struct {
	V        int    `json:"v"`
	Host     string `json:"host"`
	HostName string `json:"hostName"`
	// At is when it was sent, or when what it tells of happened.
	At    int64  `json:"at"`
	Tag   string `json:"tag"`
	Event `json:",inline"`
}

// Tag is what a device's notifications of one subject on a host share.
func Tag(key []byte, host, subject string) string {
	sum := sha256.New()
	sum.Write([]byte("kettu-push-tag/1\n"))
	sum.Write(key)
	sum.Write([]byte(host + "\n" + subject))
	return relay.Encode(sum.Sum(nil)[:16])
}

// written is the first version that is no longer than most, or nil.
func (h *Host) written(versions iter.Seq[Event], tag string, at int64, most int) []byte {
	for event := range versions {
		text, err := json.Marshal(letter{1, h.ID, h.Name, at, tag, event})
		if err == nil && len(text) <= most {
			return text
		}
	}
	return nil
}

// sealed is an envelope with the first version that fits in one, "" when none does.
func (h *Host) sealed(key []byte, versions iter.Seq[Event], tag string, at int64) string {
	text := h.written(versions, tag, at, maxSealed*3/4-sealing)
	if text == nil {
		return ""
	}
	device, err := ecdh.X25519().NewPublicKey(key)
	if err != nil {
		return ""
	}
	once, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return ""
	}
	envelope, err := seal(h.Key, device, once, text)
	if err != nil {
		return ""
	}
	return relay.Encode(envelope)
}

// seal writes an envelope: the version and a key made for it alone, then the signature and the content,
// encrypted. The signature binds both to the device.
func seal(host ed25519.PrivateKey, device *ecdh.PublicKey, once *ecdh.PrivateKey, text []byte) ([]byte, error) {
	shared, err := once.ECDH(device)
	if err != nil {
		return nil, err
	}
	public, key := once.PublicKey().Bytes(), device.Bytes()
	secrets, err := hkdf.Key(sha256.New, shared, append(append([]byte{}, public...), key...), "kettu-push-seal/1", 32+12)
	if err != nil {
		return nil, err
	}
	signed := append([]byte("kettu-push-content/1\n"), key...)
	signed = append(append(signed, public...), text...)

	envelope := make([]byte, 0, sealing+len(text))
	envelope = append(append(envelope, sealVersion), public...)
	head := len(envelope)
	envelope = append(append(envelope, ed25519.Sign(host, signed)...), text...)
	return gcm(secrets[:32]).Seal(envelope[:head], secrets[32:], envelope[head:], envelope[:head]), nil
}

// gcm is AES-GCM with a key of 16 or 32 bytes.
func gcm(key []byte) cipher.AEAD {
	block, err := aes.NewCipher(key)
	if err != nil {
		panic(err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		panic(err)
	}
	return aead
}
