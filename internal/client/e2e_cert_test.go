package client_test

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	clientcfg "go-clouddrive/internal/client/config"
	"go-clouddrive/internal/client/core"
)

// TestCertChangedWhileSyncing: a signed-in client whose server has a new
// certificate (after a reinstall) asks once, however many requests fail,
// and syncs again once the user trusts it.
func TestCertChangedWhileSyncing(t *testing.T) {
	srv, _ := startServer(t)
	hs := httptest.NewTLSServer(srv.Handler)
	t.Cleanup(hs.Close)
	ctx := context.Background()
	if _, err := srv.Store.CreateUser(ctx, "e2e", "user", 0); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOCD_NO_KEYRING", "1")
	dir := t.TempDir()
	cfgDir, syncDir := filepath.Join(dir, "cfg"), filepath.Join(dir, "sync")
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	c, err := core.Open(cfgDir, log)
	if err != nil {
		t.Fatal(err)
	}
	c.Cfg.SyncDir = syncDir
	u, _ := srv.Store.GetUserByName(ctx, "e2e")
	tok, _ := srv.Store.CreateToken(ctx, u.ID, "A")
	if err := c.Login(ctx, hs.URL, "e2e", tok, autoPrompt{"e2e passphrase"}); err != nil {
		t.Fatal(err)
	}
	want := c.Cfg.PinnedCertSHA256
	// The server is reinstalled: this computer has the old certificate pinned.
	c.Cfg.PinnedCertSHA256 = strings.Repeat("ab", 32)
	if err := c.Cfg.Save(); err != nil {
		t.Fatal(err)
	}
	c.Close()

	c, err = core.Open(cfgDir, log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	var calls atomic.Int32
	asked := make(chan string, 10)
	c.OnUntrustedCert = func(fp string, changed bool) {
		calls.Add(1)
		if !changed {
			t.Error("not reported as a changed certificate")
		}
		asked <- fp
	}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(syncDir, "a.txt"), []byte("hello"))
	var fp string
	select {
	case fp = <-asked:
	case <-time.After(30 * time.Second):
		t.Fatal("the changed certificate was not reported")
	}
	if fp != want {
		t.Fatalf("asked to trust %s, want %s", fp, want)
	}
	uploaded := func() bool {
		var n int
		srv.Store.DB.QueryRow(`SELECT COUNT(*) FROM files WHERE path='a.txt' AND deleted=0`).Scan(&n)
		return n == 1
	}
	time.Sleep(3 * time.Second) // requests keep failing meanwhile
	if uploaded() {
		t.Fatal("uploaded to a server with an untrusted certificate")
	}

	if err := c.TrustCertificate(fp); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(30 * time.Second); !uploaded(); time.Sleep(200 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no sync after trusting the new certificate")
		}
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("asked %d times, want once", n)
	}
	saved, err := clientcfg.Load(cfgDir)
	if err != nil || saved.PinnedCertSHA256 != want {
		t.Errorf("saved pin %q (%v), want %s", saved.PinnedCertSHA256, err, want)
	}
}
