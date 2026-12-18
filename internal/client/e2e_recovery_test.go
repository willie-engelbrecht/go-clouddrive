package client_test

import (
	"context"
	"path/filepath"
	"testing"
)

// TestRecoveryKey signs in a new device with the recovery key shown at
// setup, has it choose a new passphrase, and checks that the old recovery
// key stops working while the new passphrase and recovery key work.
func TestRecoveryKey(t *testing.T) {
	ctx := context.Background()
	srv, url := startServer(t)
	if _, err := srv.Store.CreateUser(ctx, "e2e", "user", 0); err != nil {
		t.Fatal(err)
	}
	lastRecoveryKey = ""
	_, a := newClient(t, srv, url, "A")
	first := lastRecoveryKey
	if first == "" {
		t.Fatal("no recovery key shown on the first device")
	}
	write(t, filepath.Join(a, "secret.txt"), []byte("only with the right key"))

	c, dirC, err := signIn(t, srv, url, "e2e", "C", autoPrompt{first})
	if err != nil {
		t.Fatalf("sign in with the recovery key: %v", err)
	}
	waitFile(t, filepath.Join(dirC, "secret.txt"), "only with the right key")
	if !c.Cfg.MustChangePassphrase {
		t.Fatal("signing in with the recovery key must ask for a new passphrase")
	}
	second, err := c.ChangePassphrase(ctx, nil, "chosen after recovery", false)
	if err != nil {
		t.Fatal(err)
	}
	if second == "" || second == first || c.Cfg.MustChangePassphrase {
		t.Fatalf("new recovery key %q, must change %v", second, c.Cfg.MustChangePassphrase)
	}

	if _, _, err := signIn(t, srv, url, "e2e", "D", autoPrompt{first}); err == nil {
		t.Fatal("the old recovery key still works")
	}
	if _, _, err := signIn(t, srv, url, "e2e", "E", autoPrompt{"chosen after recovery"}); err != nil {
		t.Fatalf("new passphrase: %v", err)
	}
	_, dirF, err := signIn(t, srv, url, "e2e", "F", autoPrompt{second})
	if err != nil {
		t.Fatalf("new recovery key: %v", err)
	}
	waitFile(t, filepath.Join(dirF, "secret.txt"), "only with the right key")

	// A was not re-encrypted: it keeps syncing without a prompt.
	write(t, filepath.Join(a, "after.txt"), []byte("still syncing"))
	waitFile(t, filepath.Join(dirF, "after.txt"), "still syncing")
}
