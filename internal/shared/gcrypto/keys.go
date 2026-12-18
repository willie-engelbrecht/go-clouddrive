// Package gcrypto implements Go-CloudDrive's client-side encryption.
//
// Key hierarchy:
//
//	passphrase --Argon2id(salt)--> KEK --wraps--> master key (one per user)
//	master key --wraps--> space key (one per space, wrapped per member)
//	space key  --wraps--> file key (random per uploaded file version)
//
// The master key is also wrapped by the recovery key, and it wraps the
// user's X25519 private key. A space key shared with another user is sealed
// to that user's public key instead of wrapped by their master key.
//
// The server only ever stores wrapped keys, so it cannot decrypt anything.
package gcrypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"hash"
	"io"

	"golang.org/x/crypto/argon2"
	"golang.org/x/crypto/hkdf"
)

const (
	KeySize  = 32
	SaltSize = 16
)

// ErrWrongKey is returned when a wrapped key cannot be opened, which for the
// master key means the passphrase was wrong.
var ErrWrongKey = errors.New("gcrypto: wrong key or passphrase")

// Argon2id parameters. Changing them breaks existing wrapped master keys.
const (
	argonTime    = 3
	argonMemory  = 64 * 1024 // KiB
	argonThreads = 4
)

// NewKey returns a random 256-bit key.
func NewKey() []byte { return random(KeySize) }

// NewSalt returns a random salt for DeriveKEK.
func NewSalt() []byte { return random(SaltSize) }

func random(n int) []byte {
	b := make([]byte, n)
	if _, err := io.ReadFull(rand.Reader, b); err != nil {
		panic("gcrypto: crypto/rand failed: " + err.Error())
	}
	return b
}

// DeriveKEK turns a passphrase into a key-encryption key.
func DeriveKEK(passphrase string, salt []byte) []byte {
	return argon2.IDKey([]byte(passphrase), salt, argonTime, argonMemory, argonThreads, KeySize)
}

// Wrap encrypts key with kek (AES-256-GCM). Output: nonce || ciphertext+tag.
func Wrap(kek, key []byte) ([]byte, error) {
	aead, err := newGCM(kek)
	if err != nil {
		return nil, err
	}
	nonce := random(aead.NonceSize())
	return aead.Seal(nonce, nonce, key, []byte("gocd-wrap-v1")), nil
}

// Unwrap reverses Wrap. It returns ErrWrongKey if kek is not the right key.
func Unwrap(kek, wrapped []byte) ([]byte, error) {
	aead, err := newGCM(kek)
	if err != nil {
		return nil, err
	}
	if len(wrapped) < aead.NonceSize()+aead.Overhead() {
		return nil, ErrWrongKey
	}
	ns := aead.NonceSize()
	key, err := aead.Open(nil, wrapped[:ns], wrapped[ns:], []byte("gocd-wrap-v1"))
	if err != nil {
		return nil, ErrWrongKey
	}
	return key, nil
}

func newGCM(key []byte) (cipher.AEAD, error) {
	if len(key) != KeySize {
		return nil, errors.New("gcrypto: key must be 32 bytes")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// MACKey derives the key used for content MACs from a space key. Content MACs
// let devices compare file contents without revealing a plain hash to the
// server.
func MACKey(spaceKey []byte) []byte {
	out := make([]byte, KeySize)
	if _, err := io.ReadFull(hkdf.New(sha256.New, spaceKey, nil, []byte("gocd-content-mac-v1")), out); err != nil {
		panic(err)
	}
	return out
}

// NewContentMAC returns a hash.Hash computing the content MAC of plaintext.
func NewContentMAC(macKey []byte) hash.Hash {
	return hmac.New(sha256.New, macKey)
}
