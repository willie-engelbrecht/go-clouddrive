package gcrypto

import (
	"bytes"
	"crypto/rand"
	"errors"
	"io"
	"strings"
	"testing"
)

func encrypt(t *testing.T, key, plain []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w, err := NewEncryptWriter(&buf, key)
	if err != nil {
		t.Fatal(err)
	}
	// Write in odd-sized pieces to exercise chunk buffering.
	for p := plain; len(p) > 0; {
		n := min(len(p), 77777)
		if _, err := w.Write(p[:n]); err != nil {
			t.Fatal(err)
		}
		p = p[n:]
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func decrypt(key, ct []byte) ([]byte, error) {
	r, err := NewDecryptReader(bytes.NewReader(ct), key)
	if err != nil {
		return nil, err
	}
	return io.ReadAll(r)
}

func TestRoundTripSizes(t *testing.T) {
	key := NewKey()
	for _, size := range []int{0, 1, 100, ChunkSize - 1, ChunkSize, ChunkSize + 1, 3*ChunkSize + 12345, 4 * ChunkSize} {
		plain := make([]byte, size)
		rand.Read(plain)
		ct := encrypt(t, key, plain)
		if int64(len(ct)) != CipherSize(int64(size)) {
			t.Errorf("size %d: cipher len %d, CipherSize says %d", size, len(ct), CipherSize(int64(size)))
		}
		got, err := decrypt(key, ct)
		if err != nil {
			t.Fatalf("size %d: decrypt: %v", size, err)
		}
		if !bytes.Equal(got, plain) {
			t.Fatalf("size %d: plaintext mismatch", size)
		}
		if size > 64 && bytes.Contains(ct, plain[:64]) {
			t.Fatalf("size %d: ciphertext contains plaintext", size)
		}
	}
}

func TestTamperAndTruncation(t *testing.T) {
	key := NewKey()
	plain := make([]byte, 2*ChunkSize+10)
	rand.Read(plain)
	ct := encrypt(t, key, plain)

	cases := map[string][]byte{
		"flip byte in chunk":   flip(ct, HeaderSize+ChunkSize+5),
		"flip byte in header":  flip(ct, HeaderSize-1),
		"drop last chunk":      ct[:HeaderSize+2*(ChunkSize+tagSize)],
		"truncate mid chunk":   ct[:len(ct)-3],
		"only header":          ct[:HeaderSize],
		"swap first two chunk": swapChunks(ct),
	}
	for name, bad := range cases {
		if _, err := decrypt(key, bad); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
	if _, err := decrypt(NewKey(), ct); !errors.Is(err, ErrWrongKey) {
		t.Errorf("wrong key: got %v, want ErrWrongKey", err)
	}
}

func flip(b []byte, i int) []byte {
	c := bytes.Clone(b)
	c[i] ^= 0x01
	return c
}

func swapChunks(ct []byte) []byte {
	c := bytes.Clone(ct)
	n := ChunkSize + tagSize
	a := c[HeaderSize : HeaderSize+n]
	b := c[HeaderSize+n : HeaderSize+2*n]
	tmp := bytes.Clone(a)
	copy(a, b)
	copy(b, tmp)
	return c
}

func TestWrapAndPassphrase(t *testing.T) {
	salt := NewSalt()
	master := NewKey()
	wrapped, err := Wrap(DeriveKEK("correct horse", salt), master)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Unwrap(DeriveKEK("correct horse", salt), wrapped)
	if err != nil || !bytes.Equal(got, master) {
		t.Fatalf("unwrap with right passphrase failed: %v", err)
	}
	if _, err := Unwrap(DeriveKEK("wrong horse", salt), wrapped); !errors.Is(err, ErrWrongKey) {
		t.Fatalf("wrong passphrase: got %v", err)
	}
}

func TestContentMAC(t *testing.T) {
	k1, k2 := MACKey(NewKey()), MACKey(NewKey())
	sum := func(k []byte, s string) []byte { m := NewContentMAC(k); m.Write([]byte(s)); return m.Sum(nil) }
	if !bytes.Equal(sum(k1, "x"), sum(k1, "x")) {
		t.Fatal("MAC not deterministic")
	}
	if bytes.Equal(sum(k1, "x"), sum(k2, "x")) || bytes.Equal(sum(k1, "x"), sum(k1, "y")) {
		t.Fatal("MAC collision")
	}
}

func TestRecoveryKey(t *testing.T) {
	k := NewRecoveryKey()
	if len(k) != 39 || strings.Count(k, "-") != 7 {
		t.Fatalf("bad format %q", k)
	}
	n, ok := NormalizeRecoveryKey(" " + strings.ToLower(strings.ReplaceAll(k, "-", " ")) + " ")
	if !ok || n != strings.ReplaceAll(k, "-", "") {
		t.Fatalf("normalize: %q %v", n, ok)
	}
	if _, ok := NormalizeRecoveryKey("my passphrase"); ok {
		t.Fatal("a passphrase looks like a recovery key")
	}
}

func TestSealOpen(t *testing.T) {
	pub, priv := NewKeyPair()
	key := NewKey()
	sealed, err := Seal(pub, key)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Open(priv, sealed)
	if err != nil || !bytes.Equal(got, key) {
		t.Fatalf("open: %v", err)
	}
	_, other := NewKeyPair()
	if _, err := Open(other, sealed); !errors.Is(err, ErrWrongKey) {
		t.Fatalf("another private key opened it: %v", err)
	}
	sealed[40] ^= 1
	if _, err := Open(priv, sealed); err == nil {
		t.Fatal("tampered sealed key opened")
	}
}
