package noise

import (
	"bytes"
	"crypto/ecdh"
	"testing"

	"github.com/kettuai/kettu/native/core/internal/remote/vectors"
)

func TestVectors(t *testing.T) {
	var file struct {
		Vectors []struct {
			Name          string        `json:"protocol_name"`
			Prologue      vectors.Hex   `json:"init_prologue"`
			Secrets       []vectors.Hex `json:"init_psks"`
			InitStatic    vectors.Hex   `json:"init_static"`
			InitEphemeral vectors.Hex   `json:"init_ephemeral"`
			InitRemote    vectors.Hex   `json:"init_remote_static"`
			RespStatic    vectors.Hex   `json:"resp_static"`
			RespEphemeral vectors.Hex   `json:"resp_ephemeral"`
			HandshakeHash vectors.Hex   `json:"handshake_hash"`
			Messages      []struct{ Payload, Ciphertext vectors.Hex }
		}
	}
	vectors.Read(t, "noise", &file)
	for _, v := range file.Vectors {
		t.Run(v.Name, func(t *testing.T) {
			options := func(static, ephemeral []byte) Options {
				o := Options{Static: key(t, static), ephemeral: key(t, ephemeral), Prologue: string(v.Prologue)}
				if len(v.Secrets) > 0 {
					o.Secret = v.Secrets[0]
				}
				return o
			}
			initiating := options(v.InitStatic, v.InitEphemeral)
			initiating.Remote = v.InitRemote
			responding := options(v.RespStatic, v.RespEphemeral)
			responding.Accept = func([]byte) bool { return true }
			initiator, responder := begin(t, initiating), begin(t, responding)
			pass(t, initiator, responder, v.Messages[0].Payload, v.Messages[0].Ciphertext)
			pass(t, responder, initiator, v.Messages[1].Payload, v.Messages[1].Ciphertext)
			if want := key(t, v.InitStatic).PublicKey().Bytes(); !bytes.Equal(responder.RemoteStatic(), want) {
				t.Errorf("the responder learned %x, not %x", responder.RemoteStatic(), want)
			}
			out, in, hash, err := initiator.Split()
			if err != nil || !bytes.Equal(hash, v.HandshakeHash) {
				t.Fatalf("the hash is %x (%v), not %x", hash, err, v.HandshakeHash)
			}
			back, forth, _, err := responder.Split()
			if err != nil {
				t.Fatal(err)
			}
			for i, m := range v.Messages[2:] {
				send, receive := out, forth
				if i%2 == 1 {
					send, receive = back, in
				}
				sealed := send.Seal(nil, m.Payload, nil)
				if !bytes.Equal(sealed, m.Ciphertext) {
					t.Errorf("message %d is %x, not %x", i+2, sealed, m.Ciphertext)
				}
				if plain, err := receive.Open(nil, sealed, nil); err != nil || !bytes.Equal(plain, m.Payload) {
					t.Errorf("message %d opens as %x (%v)", i+2, plain, err)
				}
			}
		})
	}
}

func TestRefusals(t *testing.T) {
	host, device := random(t), random(t)
	connect := func(accept func([]byte) bool) (*Handshake, *Handshake) {
		return begin(t, Options{Static: device, Remote: host.PublicKey().Bytes()}), begin(t, Options{Static: host, Accept: accept})
	}
	yes := func([]byte) bool { return true }

	initiator, responder := connect(func(key []byte) bool { return !bytes.Equal(key, device.PublicKey().Bytes()) })
	message, _ := initiator.Write(nil)
	if _, err := responder.Read(message); err != ErrRefused {
		t.Errorf("a key that is not accepted gives %v", err)
	}
	if _, err := responder.Write(nil); err == nil {
		t.Error("a handshake goes on after it failed")
	}

	initiator, responder = connect(yes)
	message, _ = initiator.Write([]byte("hello"))
	message[len(message)-1] ^= 1
	if _, err := responder.Read(message); err == nil {
		t.Error("a changed message is taken")
	}
	if _, _, _, err := responder.Split(); err == nil {
		t.Error("a failed handshake is split")
	}

	_, responder = connect(yes)
	if _, err := responder.Read(make([]byte, 96)); err == nil { // A low-order key gives a secret of zeros.
		t.Error("a low-order key is taken")
	}

	initiator, responder = connect(yes)
	message, _ = initiator.Write(nil)
	responder.Read(message)
	answer, _ := responder.Write(nil)
	if _, err := initiator.Read(answer); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := initiator.Split(); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := initiator.Split(); err == nil {
		t.Error("a handshake is split twice")
	}

	paired, _ := New(Options{Static: device, Remote: host.PublicKey().Bytes(), Secret: make([]byte, 32)})
	message, _ = paired.Write(nil)
	_, responder = connect(yes)
	if _, err := responder.Read(message); err == nil {
		t.Error("a pairing handshake is taken as a paired device's")
	}
}

func pass(t *testing.T, from, to *Handshake, payload, want []byte) {
	t.Helper()
	message, err := from.Write(payload)
	if err != nil || !bytes.Equal(message, want) {
		t.Fatalf("writes %x (%v), not %x", message, err, want)
	}
	if read, err := to.Read(message); err != nil || !bytes.Equal(read, payload) {
		t.Fatalf("reads %x (%v), not %x", read, err, payload)
	}
}

func begin(t *testing.T, options Options) *Handshake {
	t.Helper()
	h, err := New(options)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func key(t *testing.T, raw []byte) *ecdh.PrivateKey {
	t.Helper()
	k, err := PrivateKey(raw)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func random(t *testing.T) *ecdh.PrivateKey {
	t.Helper()
	k, err := ecdh.X25519().GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	return k
}
