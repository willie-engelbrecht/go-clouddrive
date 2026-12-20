package gcrypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"strings"

	"golang.org/x/crypto/hkdf"

	"go-clouddrive/internal/shared/proto"
)

// A vault is a space whose key needs a password of its own. Its key is
// stored locked by the password (LockKey) and that, like any shared key, is
// sealed to each member's public key: neither the server nor a device the
// user is signed in on can open a vault without the password.

// LockKey encrypts a vault's space key with its password. The result is a
// salt followed by the wrapped key; it is longer than KeySize, so it is
// never mistaken for a usable key.
func LockKey(password string, key []byte) ([]byte, error) {
	salt := NewSalt()
	w, err := Wrap(DeriveKEK(password, salt), key)
	if err != nil {
		return nil, err
	}
	return append(salt, w...), nil
}

// UnlockKey reverses LockKey; ErrWrongKey means the password is wrong.
func UnlockKey(password string, locked []byte) ([]byte, error) {
	if len(locked) < SaltSize {
		return nil, ErrWrongKey
	}
	return Unwrap(DeriveKEK(password, locked[:SaltSize]), locked[SaltSize:])
}

// RecoveryKeyPair derives the X25519 key pair of a (normalized) recovery
// key. A copy of each vault key is sealed to the public key, so the recovery
// key opens vaults while the devices, which know only the public key, do
// not. The recovery key is random, so it needs no slow derivation.
func RecoveryKeyPair(recovery string) (pub, priv []byte) {
	priv = derive([]byte(recovery), "gocd-vault-recovery-v1")
	k, err := ecdh.X25519().NewPrivateKey(priv)
	if err != nil {
		panic("gcrypto: " + err.Error())
	}
	return k.PublicKey().Bytes(), priv
}

func derive(secret []byte, purpose string) []byte {
	out := make([]byte, KeySize)
	if _, err := io.ReadFull(hkdf.New(sha256.New, secret, nil, []byte(purpose)), out); err != nil {
		panic(err)
	}
	return out
}

// Names encrypts the file and folder names of a vault. Each name of a path
// is encrypted on its own and always to the same text, so the server can
// still move and look up paths; it sees the folder structure, name lengths
// and which names are equal, but not the names.
type Names struct{ enc, mac []byte }

var (
	nameEnc = base64.RawURLEncoding.Strict()
	errName = errors.New("gcrypto: bad encrypted name")
)

// NewNames returns the name cipher of a vault's space key.
func NewNames(spaceKey []byte) *Names {
	return &Names{derive(spaceKey, "gocd-name-enc-v1"), derive(spaceKey, "gocd-name-mac-v1")}
}

// iv is a MAC of the name: it is both the nonce and the authentication tag
// (the SIV construction), which makes encryption deterministic.
func (n *Names) iv(name []byte) []byte {
	m := hmac.New(sha256.New, n.mac)
	m.Write(name)
	return m.Sum(nil)[:aes.BlockSize]
}

func (n *Names) xor(iv, b []byte) []byte {
	block, err := aes.NewCipher(n.enc)
	if err != nil {
		panic(err)
	}
	out := make([]byte, len(b))
	cipher.NewCTR(block, iv).XORKeyStream(out, b)
	return out
}

// Encrypt encrypts each name of a path.
func (n *Names) Encrypt(p string) (string, error) {
	p, err := proto.CleanPath(p)
	if err != nil || p == "" {
		return p, err
	}
	parts := strings.Split(p, "/")
	for i, s := range parts {
		iv := n.iv([]byte(s))
		parts[i] = nameEnc.EncodeToString(append(iv, n.xor(iv, []byte(s))...))
	}
	return strings.Join(parts, "/"), nil
}

// Decrypt reverses Encrypt. The server cannot check encrypted names, so
// names that would lead out of the folder are refused here.
func (n *Names) Decrypt(p string) (string, error) {
	if p == "" {
		return "", nil
	}
	parts := strings.Split(p, "/")
	for i, s := range parts {
		b, err := nameEnc.DecodeString(s)
		if err != nil || len(b) <= aes.BlockSize {
			return "", errName
		}
		iv := b[:aes.BlockSize]
		name := n.xor(iv, b[aes.BlockSize:])
		if !hmac.Equal(iv, n.iv(name)) || string(name) == "." || string(name) == ".." || strings.ContainsAny(string(name), "/\\\x00") {
			return "", errName
		}
		parts[i] = string(name)
	}
	return strings.Join(parts, "/"), nil
}
