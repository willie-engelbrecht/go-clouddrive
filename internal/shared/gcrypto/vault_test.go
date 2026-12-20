package gcrypto

import (
	"bytes"
	"errors"
	"testing"
)

func TestVaultKey(t *testing.T) {
	key := NewKey()
	locked, err := LockKey("vault password", key)
	if err != nil {
		t.Fatal(err)
	}
	if len(locked) == KeySize {
		t.Fatal("a locked key must not look like a key")
	}
	if got, err := UnlockKey("vault password", locked); err != nil || !bytes.Equal(got, key) {
		t.Fatalf("unlock: %v", err)
	}
	for _, bad := range [][]byte{locked, nil, locked[:20]} {
		if _, err := UnlockKey("other password", bad); !errors.Is(err, ErrWrongKey) {
			t.Fatalf("wrong password: %v", err)
		}
	}

	rec, _ := NormalizeRecoveryKey(NewRecoveryKey())
	pub, priv := RecoveryKeyPair(rec)
	if again, _ := RecoveryKeyPair(rec); !bytes.Equal(pub, again) {
		t.Fatal("the recovery key pair must always be the same")
	}
	sealed, err := Seal(pub, key)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := Open(priv, sealed); err != nil || !bytes.Equal(got, key) {
		t.Fatalf("recovery: %v", err)
	}
}

func TestVaultNames(t *testing.T) {
	n := NewNames(NewKey())
	for _, p := range []string{"", "a", "Photos/2026/ünïcödé name.jpg", "x/x"} {
		e, err := n.Encrypt(p)
		if err != nil {
			t.Fatal(err)
		}
		if again, _ := n.Encrypt(p); again != e {
			t.Fatal("encryption must be deterministic")
		}
		if p != "" && e == p {
			t.Fatal("not encrypted")
		}
		if d, err := n.Decrypt(e); err != nil || d != p {
			t.Fatalf("%q decrypts to %q, %v", p, d, err)
		}
	}
	dir, _ := n.Encrypt("docs")
	file, _ := n.Encrypt("docs/a.txt")
	if file[:len(dir)+1] != dir+"/" {
		t.Fatal("a folder's name must be the prefix of its files")
	}
	// Names a malicious member could make, and damaged or foreign ones.
	seal := func(name string) string {
		iv := n.iv([]byte(name))
		return nameEnc.EncodeToString(append(iv, n.xor(iv, []byte(name))...))
	}
	foreign, _ := NewNames(NewKey()).Encrypt("a")
	for _, bad := range []string{seal(".."), seal("."), seal("a/b"), seal(`..\x`), seal("a\x00"), seal(""), "plain.txt", dir[:len(dir)-2] + "AA", foreign, dir + "//" + dir} {
		if p, err := n.Decrypt(bad); err == nil {
			t.Errorf("%q decrypted to %q", bad, p)
		}
	}
}
