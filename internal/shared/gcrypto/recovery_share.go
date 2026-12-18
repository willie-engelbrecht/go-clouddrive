package gcrypto

import (
	"crypto/ecdh"
	"crypto/sha256"
	"encoding/base32"
	"errors"
	"strings"
)

// ---- recovery key ----

// A recovery key is 160 random bits written as 32 base32 characters in
// groups of four. Like a passphrase it wraps the master key (through
// DeriveKEK with its own salt), so it opens everything if the passphrase is
// forgotten.

var recoveryEnc = base32.StdEncoding.WithPadding(base32.NoPadding)

// NewRecoveryKey returns a new recovery key, e.g. "ABCD-EFGH-...".
func NewRecoveryKey() string {
	s := recoveryEnc.EncodeToString(random(20))
	var groups []string
	for i := 0; i < len(s); i += 4 {
		groups = append(groups, s[i:i+4])
	}
	return strings.Join(groups, "-")
}

// NormalizeRecoveryKey returns the canonical form of something typed as a
// recovery key (any case, with or without dashes and spaces), and whether it
// has the shape of one.
func NormalizeRecoveryKey(s string) (string, bool) {
	s = strings.ToUpper(strings.NewReplacer("-", "", " ", "").Replace(strings.TrimSpace(s)))
	if len(s) != 32 {
		return "", false
	}
	if _, err := recoveryEnc.DecodeString(s); err != nil {
		return "", false
	}
	return s, true
}

// ---- sharing ----

// NewKeyPair returns an X25519 key pair. The public key lets others seal
// space keys for this user; the private key (wrapped by the master key)
// opens them.
func NewKeyPair() (pub, priv []byte) {
	k, err := ecdh.X25519().GenerateKey(randReader{})
	if err != nil {
		panic("gcrypto: " + err.Error())
	}
	return k.PublicKey().Bytes(), k.Bytes()
}

// Seal encrypts key so that only the holder of the private key for pub can
// open it: an ephemeral X25519 exchange, SHA-256 of the shared secret and
// both public keys as the wrapping key. The result is the ephemeral public
// key followed by the wrapped key.
func Seal(pub, key []byte) ([]byte, error) {
	peer, err := ecdh.X25519().NewPublicKey(pub)
	if err != nil {
		return nil, err
	}
	eph, err := ecdh.X25519().GenerateKey(randReader{})
	if err != nil {
		return nil, err
	}
	secret, err := eph.ECDH(peer)
	if err != nil {
		return nil, err
	}
	w, err := Wrap(sealKEK(secret, eph.PublicKey().Bytes(), pub), key)
	if err != nil {
		return nil, err
	}
	return append(eph.PublicKey().Bytes(), w...), nil
}

// Open reverses Seal with the private key.
func Open(priv, sealed []byte) ([]byte, error) {
	if len(sealed) < 32 {
		return nil, errors.New("gcrypto: sealed key too short")
	}
	k, err := ecdh.X25519().NewPrivateKey(priv)
	if err != nil {
		return nil, err
	}
	ephPub, err := ecdh.X25519().NewPublicKey(sealed[:32])
	if err != nil {
		return nil, err
	}
	secret, err := k.ECDH(ephPub)
	if err != nil {
		return nil, err
	}
	return Unwrap(sealKEK(secret, sealed[:32], k.PublicKey().Bytes()), sealed[32:])
}

func sealKEK(secret, ephPub, pub []byte) []byte {
	h := sha256.New()
	h.Write([]byte("go-clouddrive seal v1"))
	h.Write(secret)
	h.Write(ephPub)
	h.Write(pub)
	return h.Sum(nil)
}

type randReader struct{}

func (randReader) Read(p []byte) (int, error) { copy(p, random(len(p))); return len(p), nil }
