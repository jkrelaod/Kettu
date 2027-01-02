// Package noise does the handshakes a device and a computer run, Noise_IK_25519_AESGCM_SHA256 for
// a paired device and Noise_IKpsk1_25519_AESGCM_SHA256 for pairing, as revision 34 of the Noise
// Protocol Framework defines them, and the ciphers they end in.
package noise

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"math"
)

const (
	// MaxMessage is the largest Noise message, handshake or transport.
	MaxMessage = 65535
	// Overhead is what sealing adds to a message.
	Overhead = 16
	// KeySize is the length of every key here, public, private and shared.
	KeySize = 32
)

// Prologue binds both handshakes to this channel format, so that a later one cannot be mistaken
// for it.
const Prologue = "kettu-channel/1"

var (
	errTooLong  = errors.New("the Noise message is too long")
	errTooShort = errors.New("the Noise message is too short")
	errOpen     = errors.New("the Noise message failed to decrypt")
	errOrder    = errors.New("the Noise handshake is not at this step")
	errKey      = errors.New("the Noise key exchange failed")
	// ErrRefused says that the responder does not take the initiator's key.
	ErrRefused = errors.New("the Noise static key was refused")
)

// PrivateKey reads the 32 raw bytes of an X25519 private key.
func PrivateKey(raw []byte) (*ecdh.PrivateKey, error) { return ecdh.X25519().NewPrivateKey(raw) }

// Cipher is AES-256-GCM for one direction: every message takes the next nonce, 32 zero bits and a
// 64-bit counter. It is used by one goroutine at a time.
type Cipher struct {
	aead  cipher.AEAD
	nonce [12]byte
	next  uint64
}

// NewCipher is a cipher on the 32-byte key.
func NewCipher(key []byte) *Cipher {
	c := &Cipher{}
	c.setKey(key)
	return c
}

func (c *Cipher) setKey(key []byte) {
	block, err := aes.NewCipher(key)
	if err != nil {
		panic(err) // Keys come out of SHA-256 or the cipher itself, so they have the right length.
	}
	c.aead, err = cipher.NewGCM(block)
	if err != nil {
		panic(err)
	}
}

func (c *Cipher) take() []byte {
	// The last nonce belongs to Rekey. No key carries as many messages.
	if c.next == math.MaxUint64 {
		panic("the Noise nonces are used up")
	}
	binary.BigEndian.PutUint64(c.nonce[4:], c.next)
	c.next++
	return c.nonce[:]
}

// Seal encrypts plain behind dst, which may have its array: Seal(buf[:0], buf) works in place.
func (c *Cipher) Seal(dst, plain, ad []byte) []byte { return c.aead.Seal(dst, c.take(), plain, ad) }

// Open decrypts behind dst, which may share the array of sealed in the same way. A message that
// fails uses its nonce up as well.
func (c *Cipher) Open(dst, sealed, ad []byte) ([]byte, error) {
	if len(sealed) > MaxMessage {
		return nil, errTooLong
	}
	plain, err := c.aead.Open(dst, c.take(), sealed, ad)
	if err != nil {
		return nil, errOpen
	}
	return plain, nil
}

// Rekey changes the key for the messages after it, and goes on counting.
func (c *Cipher) Rekey() {
	nonce := [12]byte{4: 255, 255, 255, 255, 255, 255, 255, 255}
	var zeros [KeySize]byte
	c.setKey(c.aead.Seal(nil, nonce[:], zeros[:], nil)[:KeySize])
}

// Options are what one side brings to a handshake.
type Options struct {
	Static *ecdh.PrivateKey
	// Remote is the responder's public key, which the initiator knows beforehand; nil makes this
	// side the responder.
	Remote []byte
	// Secret is the pre-shared key of 32 bytes, which turns IK into IKpsk1.
	Secret []byte
	// Prologue is used in place of the channel's when it is not empty.
	Prologue string
	// Accept decides on the initiator's key as soon as the first message names it, before anything
	// behind it is decrypted.
	Accept func(publicKey []byte) bool
	// ephemeral is fixed by tests alone.
	ephemeral *ecdh.PrivateKey
}

// Handshake is one side of the two messages. Any failure ends it for good.
type Handshake struct {
	Options
	chainingKey, hash []byte
	cipher            *Cipher
	remoteStatic      *ecdh.PublicKey
	remoteEphemeral   *ecdh.PublicKey
	step              int
}

// New begins a handshake.
func New(options Options) (*Handshake, error) {
	name := "Noise_IK_25519_AESGCM_SHA256"
	if options.Secret != nil {
		name = "Noise_IKpsk1_25519_AESGCM_SHA256"
		if len(options.Secret) != KeySize {
			return nil, errors.New("a pre-shared key is 32 bytes")
		}
	}
	if options.Prologue == "" {
		options.Prologue = Prologue
	}
	h := &Handshake{Options: options, hash: make([]byte, sha256.Size)}
	copy(h.hash, name) // Both names fit, so neither is hashed.
	h.chainingKey = bytes.Clone(h.hash)
	h.mixHash([]byte(options.Prologue))
	if options.Remote == nil {
		h.mixHash(options.Static.PublicKey().Bytes())
		return h, nil
	}
	var err error
	if h.remoteStatic, err = ecdh.X25519().NewPublicKey(options.Remote); err != nil {
		return nil, err
	}
	h.mixHash(options.Remote)
	return h, nil
}

// Write makes this side's message: the initiator's is the first, the responder's the second.
func (h *Handshake) Write(payload []byte) ([]byte, error) {
	first := h.Remote != nil
	next, err := h.begin(first)
	if err != nil {
		return nil, err
	}
	ephemeral := h.ephemeral
	if ephemeral == nil {
		if ephemeral, err = ecdh.X25519().GenerateKey(rand.Reader); err != nil {
			return nil, err
		}
		h.ephemeral = ephemeral
	}
	out := ephemeral.PublicKey().Bytes()
	h.mixEphemeral(out)
	if first {
		if err := h.mixShared(ephemeral, h.remoteStatic); err != nil {
			return nil, err
		}
		out = append(out, h.seal(h.Static.PublicKey().Bytes())...)
		if err := h.mixShared(h.Static, h.remoteStatic); err != nil {
			return nil, err
		}
		h.mixSecret()
	} else {
		if err := h.mixShared(ephemeral, h.remoteEphemeral); err != nil {
			return nil, err
		}
		if err := h.mixShared(ephemeral, h.remoteStatic); err != nil {
			return nil, err
		}
	}
	out = append(out, h.seal(payload)...)
	if len(out) > MaxMessage {
		return nil, errTooLong
	}
	h.step = next
	return out, nil
}

// Read takes the other side's message and returns what it carries.
func (h *Handshake) Read(message []byte) ([]byte, error) {
	first := h.Remote == nil
	next, err := h.begin(first)
	if err != nil {
		return nil, err
	}
	if len(message) > MaxMessage {
		return nil, errTooLong
	}
	if len(message) < KeySize {
		return nil, errTooShort
	}
	if h.remoteEphemeral, err = ecdh.X25519().NewPublicKey(message[:KeySize]); err != nil {
		return nil, err
	}
	h.mixEphemeral(message[:KeySize])
	message = message[KeySize:]
	if first {
		if err := h.mixShared(h.Static, h.remoteEphemeral); err != nil {
			return nil, err
		}
		if len(message) < KeySize+Overhead {
			return nil, errTooShort
		}
		key, err := h.open(message[:KeySize+Overhead])
		if err != nil {
			return nil, err
		}
		if h.Accept == nil || !h.Accept(key) {
			return nil, ErrRefused
		}
		if h.remoteStatic, err = ecdh.X25519().NewPublicKey(key); err != nil {
			return nil, err
		}
		message = message[KeySize+Overhead:]
		if err := h.mixShared(h.Static, h.remoteStatic); err != nil {
			return nil, err
		}
		h.mixSecret()
	} else {
		if err := h.mixShared(h.ephemeral, h.remoteEphemeral); err != nil {
			return nil, err
		}
		if err := h.mixShared(h.Static, h.remoteEphemeral); err != nil {
			return nil, err
		}
	}
	payload, err := h.open(message)
	if err != nil {
		return nil, err
	}
	h.step = next
	return payload, nil
}

// RemoteStatic is the other side's public key, which the responder learns from the first message.
func (h *Handshake) RemoteStatic() []byte {
	if h.remoteStatic == nil {
		return nil
	}
	return h.remoteStatic.Bytes()
}

// Split ends the handshake in one cipher for each direction, and the hash both sides share.
func (h *Handshake) Split() (send, receive *Cipher, hash []byte, err error) {
	if h.step != 2 {
		return nil, nil, nil, errOrder
	}
	h.step = -1 // A second pair would use every nonce again.
	keys := h.derive(nil, 2)
	send, receive = NewCipher(keys[0]), NewCipher(keys[1])
	if h.Remote == nil {
		send, receive = receive, send
	}
	return send, receive, h.hash, nil
}

// begin takes the step of the initiator's message, or else of the responder's, and returns the one
// behind it. Until that is set the handshake counts as failed.
func (h *Handshake) begin(first bool) (next int, err error) {
	next = 2
	if first {
		next = 1
	}
	if h.step != next-1 {
		return 0, errOrder
	}
	h.step = -1
	return next, nil
}

func (h *Handshake) mixHash(data []byte) {
	sum := sha256.New()
	sum.Write(h.hash)
	sum.Write(data)
	h.hash = sum.Sum(nil)
}

// derive is Noise's HKDF, whose first output is the next chaining key.
func (h *Handshake) derive(input []byte, outputs int) [][]byte {
	mac := func(key []byte, parts ...[]byte) []byte {
		sum := hmac.New(sha256.New, key)
		for _, part := range parts {
			sum.Write(part)
		}
		return sum.Sum(nil)
	}
	key := mac(h.chainingKey, input)
	out := make([][]byte, outputs)
	var previous []byte
	for i := range out {
		previous = mac(key, previous, []byte{byte(i + 1)})
		out[i] = previous
	}
	return out
}

func (h *Handshake) mixKey(input []byte) {
	keys := h.derive(input, 2)
	h.chainingKey, h.cipher = keys[0], NewCipher(keys[1])
}

func (h *Handshake) mixSecret() {
	if h.Secret == nil {
		return
	}
	keys := h.derive(h.Secret, 3)
	h.chainingKey = keys[0]
	h.mixHash(keys[1])
	h.cipher = NewCipher(keys[2])
}

func (h *Handshake) mixEphemeral(public []byte) {
	h.mixHash(public)
	if h.Secret != nil {
		h.mixKey(public)
	}
}

func (h *Handshake) mixShared(private *ecdh.PrivateKey, public *ecdh.PublicKey) error {
	shared, err := private.ECDH(public) // Refuses a low-order key, whose secret would be zeros.
	if err != nil {
		return errKey
	}
	h.mixKey(shared)
	return nil
}

func (h *Handshake) seal(plain []byte) []byte {
	sealed := h.cipher.Seal(nil, plain, h.hash)
	h.mixHash(sealed)
	return sealed
}

func (h *Handshake) open(sealed []byte) ([]byte, error) {
	plain, err := h.cipher.Open(nil, sealed, h.hash)
	if err != nil {
		return nil, err
	}
	h.mixHash(sealed)
	return plain, nil
}
