package gcrypto

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
)

// vectorsDir holds the test vectors of the Android app (mobile/), which
// re-implements this package in Kotlin.
const vectorsDir = "../../../mobile/android/app/src/test/resources/vectors"

// VectorPlain is the plaintext of the stream vectors: byte i is (i*7+3)&0xff.
func vectorPlain(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i*7 + 3)
	}
	return b
}

// TestWriteVectors writes the vectors the Kotlin tests check against. It
// runs only with GOCD_WRITE_VECTORS=1; the files are committed.
func TestWriteVectors(t *testing.T) {
	if os.Getenv("GOCD_WRITE_VECTORS") != "1" {
		t.Skip("set GOCD_WRITE_VECTORS=1 to write the Android test vectors")
	}
	if err := os.MkdirAll(vectorsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	h := hex.EncodeToString
	v := map[string]any{}

	salt := NewSalt()
	kek := DeriveKEK("correct horse", salt)
	v["kek"] = map[string]string{"pass": "correct horse", "salt": h(salt), "kek": h(kek)}

	key := NewKey()
	wrapped, _ := Wrap(kek, key)
	v["wrap"] = map[string]string{"kek": h(kek), "key": h(key), "wrapped": h(wrapped)}

	spaceKey := NewKey()
	m := NewContentMAC(MACKey(spaceKey))
	m.Write([]byte("hello, world"))
	v["mac"] = map[string]string{"space_key": h(spaceKey), "mac_key": h(MACKey(spaceKey)), "data": "hello, world", "mac": h(m.Sum(nil))}

	var streams []map[string]any
	for _, n := range []int{0, 100, ChunkSize, ChunkSize + 5} {
		var buf bytes.Buffer
		w, _ := NewEncryptWriter(&buf, spaceKey)
		w.Write(vectorPlain(n))
		w.Close()
		name := fmt.Sprintf("stream-%d.bin", n)
		if err := os.WriteFile(filepath.Join(vectorsDir, name), buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(buf.Bytes())
		streams = append(streams, map[string]any{"size": n, "file": name, "cipher_sha256": h(sum[:])})
	}
	for _, n := range []int{0, 100, 3 * ChunkSize} {
		var buf bytes.Buffer
		w, _ := NewCompressingEncryptWriter(&buf, spaceKey)
		w.Write(vectorPlain(n))
		w.Close()
		name := fmt.Sprintf("stream-zstd-%d.bin", n)
		if err := os.WriteFile(filepath.Join(vectorsDir, name), buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(buf.Bytes())
		streams = append(streams, map[string]any{"size": n, "file": name, "cipher_sha256": h(sum[:])})
	}
	v["streams"] = map[string]any{"space_key": h(spaceKey), "items": streams}

	pub, priv := NewKeyPair()
	sealed, _ := Seal(pub, key)
	v["seal"] = map[string]string{"pub": h(pub), "priv": h(priv), "key": h(key), "sealed": h(sealed)}

	locked, _ := LockKey("vault pass", key)
	v["vault"] = map[string]string{"password": "vault pass", "key": h(key), "locked": h(locked)}

	rk := NewRecoveryKey()
	norm, _ := NormalizeRecoveryKey(rk)
	rpub, rpriv := RecoveryKeyPair(norm)
	v["recovery"] = map[string]string{"key": rk, "normalized": norm, "pub": h(rpub), "priv": h(rpriv)}

	names := NewNames(spaceKey)
	var items []map[string]string
	for _, p := range []string{"a.txt", "Photos/2024/IMG 1.jpg", "ünïcødé/файл.pdf"} {
		enc, _ := names.Encrypt(p)
		items = append(items, map[string]string{"plain": p, "enc": enc})
	}
	v["names"] = map[string]any{"space_key": h(spaceKey), "items": items}

	b, _ := json.MarshalIndent(v, "", "  ")
	if err := os.WriteFile(filepath.Join(vectorsDir, "vectors.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestKotlinVectors decrypts what the Kotlin tests wrote (kotlin.json, made
// by CryptoTest in mobile/android), so both directions are checked.
func TestKotlinVectors(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(vectorsDir, "kotlin.json"))
	if err != nil {
		t.Skip("no kotlin.json; run the Android unit tests first")
	}
	var v struct {
		Passphrase, Salt, Wrapped, SpaceKey, Stream, StreamZstd, Sha256, Sealed, Priv, Locked, Password, Key, NameEnc, NamePlain string
		Size                                                                                                                     int
	}
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	d := func(s string) []byte {
		b, err := hex.DecodeString(s)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	key := d(v.Key)
	if got, err := Unwrap(DeriveKEK(v.Passphrase, d(v.Salt)), d(v.Wrapped)); err != nil || !bytes.Equal(got, key) {
		t.Fatalf("unwrap: %v", err)
	}
	stream := d(v.Stream)
	r, err := NewDecryptReader(bytes.NewReader(stream), d(v.SpaceKey))
	if err != nil {
		t.Fatal(err)
	}
	plain, err := io.ReadAll(r)
	if err != nil || !bytes.Equal(plain, vectorPlain(v.Size)) {
		t.Fatalf("stream: %v (len %d, want %d)", err, len(plain), v.Size)
	}
	if zs := d(v.StreamZstd); string(zs[:4]) != "GCD2" || len(zs) > v.Size/10 {
		t.Fatalf("compressed stream: magic %q, %d bytes for %d", zs[:4], len(zs), v.Size)
	} else if r, err := NewDecryptReader(bytes.NewReader(zs), d(v.SpaceKey)); err != nil {
		t.Fatal(err)
	} else if plain, err := io.ReadAll(r); err != nil || !bytes.Equal(plain, vectorPlain(v.Size)) {
		t.Fatalf("compressed stream: %v (len %d, want %d)", err, len(plain), v.Size)
	}
	if got, err := Open(d(v.Priv), d(v.Sealed)); err != nil || !bytes.Equal(got, key) {
		t.Fatalf("open: %v", err)
	}
	if got, err := UnlockKey(v.Password, d(v.Locked)); err != nil || !bytes.Equal(got, key) {
		t.Fatalf("unlock: %v", err)
	}
	if got, err := NewNames(d(v.SpaceKey)).Decrypt(v.NameEnc); err != nil || got != v.NamePlain {
		t.Fatalf("names: %q %v", got, err)
	}
}
