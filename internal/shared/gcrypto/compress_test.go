package gcrypto

import (
	"bytes"
	"crypto/rand"
	"errors"
	"io"
	"strings"
	"testing"
)

func encryptCompressed(t *testing.T, key, plain []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w, err := NewCompressingEncryptWriter(&buf, key)
	if err != nil {
		t.Fatal(err)
	}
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

// TestCompressedRoundTrip checks the "GCD2" format: compressible content
// shrinks, everything decrypts back to the original, and the plain format
// still reads.
func TestCompressedRoundTrip(t *testing.T) {
	key := NewKey()
	text := []byte(strings.Repeat("Go-CloudDrive compresses this line. ", 200000)) // ~7 MB
	random := make([]byte, 3*ChunkSize+5)
	rand.Read(random)
	for name, plain := range map[string][]byte{"empty": {}, "small": []byte("hi"), "text": text, "random": random} {
		ct := encryptCompressed(t, key, plain)
		if string(ct[:4]) != "GCD2" {
			t.Fatalf("%s: magic %q", name, ct[:4])
		}
		got, err := decrypt(key, ct)
		if err != nil || !bytes.Equal(got, plain) {
			t.Fatalf("%s: decrypt: %v, equal %v", name, err, bytes.Equal(got, plain))
		}
		if name == "text" && int64(len(ct)) > CipherSize(int64(len(plain)))/20 {
			t.Errorf("text: %d bytes encrypted from %d, expected strong compression", len(ct), len(plain))
		}
	}
	if got, err := decrypt(key, encrypt(t, key, text)); err != nil || !bytes.Equal(got, text) {
		t.Fatalf("GCD1 after GCD2 support: %v", err)
	}
}

// TestCompressedTamper checks that the compression flag is authenticated and
// that damage is reported as ErrCorrupt.
func TestCompressedTamper(t *testing.T) {
	key := NewKey()
	plain := []byte(strings.Repeat("abc", 1000000))
	ct := encryptCompressed(t, key, plain)
	asPlain := append([]byte("GCD1"), ct[4:]...)
	plainCT := encrypt(t, key, plain)
	asZstd := append([]byte("GCD2"), plainCT[4:]...)
	for name, bad := range map[string][]byte{
		"GCD2 relabelled GCD1": asPlain,
		"GCD1 relabelled GCD2": asZstd,
		"flip byte":            flip(ct, HeaderSize+10),
		"truncate":             ct[:len(ct)-3],
	} {
		if _, err := decrypt(key, bad); !errors.Is(err, ErrCorrupt) {
			t.Errorf("%s: got %v, want ErrCorrupt", name, err)
		}
	}
	// A broken download is not reported as corrupt data.
	broken := errors.New("connection reset")
	r, err := NewDecryptReader(io.MultiReader(bytes.NewReader(ct[:HeaderSize+100]), errReader{broken}), key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(r); !errors.Is(err, broken) {
		t.Errorf("broken download: got %v, want %v", err, broken)
	}
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }
