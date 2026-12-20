package client_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go-clouddrive/internal/client/cloudfiles"
)

// TestExplorerStatus checks the sync status shown in Explorer: client A's
// folder is registered as a sync root (under a test account, so a real
// registration is left alone) and its items must end up marked in sync.
func TestExplorerStatus(t *testing.T) {
	srv, url := startServer(t)
	if _, err := srv.Store.CreateUser(context.Background(), "e2e", "user", 0); err != nil {
		t.Fatal(err)
	}
	ca, a := newClient(t, srv, url, "A")
	_, b := newClient(t, srv, url, "B")

	// Files that exist before the folder is registered (an upgrade from a
	// version without status icons): one already synced, two not yet.
	write(t, filepath.Join(a, "synced-before.txt"), []byte("kept"))
	waitSame(t, a, b, 30*time.Second)
	ca.Stop()
	write(t, filepath.Join(a, "old.txt"), []byte("old"))
	write(t, filepath.Join(a, "docs", "a.txt"), []byte("a"))
	if err := cloudfiles.Register("e2etest", "Go-CloudDrive (test)", a, ""); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ca.Stop()
		if err := cloudfiles.Unregister("e2etest"); err != nil {
			t.Error(err)
		}
	})
	if err := ca.Start(); err != nil {
		t.Fatal(err)
	}

	// waitStatus polls until path is a placeholder with the wanted state and
	// reports whether it was seen pending on the way.
	waitStatus := func(path string, inSync bool, timeout time.Duration) (sawPending bool) {
		t.Helper()
		deadline := time.Now().Add(timeout)
		var st cloudfiles.Status
		var err error
		for time.Now().Before(deadline) {
			st, err = cloudfiles.StatusOf(path)
			if err == nil && st.Placeholder && !st.InSync {
				sawPending = true
			}
			if err == nil && st.Placeholder && st.Pinned && st.InSync == inSync {
				return sawPending
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("%s: status %+v (err %v), want in sync = %v", path, st, err, inSync)
		return
	}

	for _, p := range []string{"synced-before.txt", "old.txt", "docs", filepath.Join("docs", "a.txt"), ""} {
		waitStatus(filepath.Join(a, p), true, 30*time.Second)
	}
	waitSame(t, a, b, 30*time.Second)
	t.Cleanup(func() {
		// Converting synced files must not make them look deleted.
		for _, dir := range []string{a, b} {
			if got, err := os.ReadFile(filepath.Join(dir, "synced-before.txt")); string(got) != "kept" {
				t.Errorf("synced-before.txt in %s: %q %v", dir, got, err)
			}
		}
	})

	t.Run("new file is pending, then synced", func(t *testing.T) {
		p := filepath.Join(a, "docs", "new.txt")
		write(t, p, []byte("new"))
		if !waitStatus(p, true, 30*time.Second) {
			t.Error("new file was never shown as pending")
		}
		waitStatus(filepath.Join(a, "docs"), true, 15*time.Second)
	})

	t.Run("edited file is pending, then synced", func(t *testing.T) {
		p := filepath.Join(a, "old.txt")
		write(t, p, []byte("edited"))
		if st, _ := cloudfiles.StatusOf(p); st.InSync {
			t.Error("edited file still shown in sync")
		}
		waitStatus(p, true, 30*time.Second)
		waitSame(t, a, b, 30*time.Second)
	})

	t.Run("downloaded file is synced", func(t *testing.T) {
		write(t, filepath.Join(b, "from-b", "remote.txt"), []byte("remote"))
		waitSame(t, a, b, 30*time.Second)
		waitStatus(filepath.Join(a, "from-b", "remote.txt"), true, 15*time.Second)
		waitStatus(filepath.Join(a, "from-b"), true, 15*time.Second)
	})

	t.Run("rename and delete", func(t *testing.T) {
		if err := os.Rename(filepath.Join(a, "docs"), filepath.Join(a, "papers")); err != nil {
			t.Fatal(err)
		}
		os.Remove(filepath.Join(a, "from-b", "remote.txt"))
		waitSame(t, a, b, 30*time.Second)
		waitStatus(filepath.Join(a, "papers", "a.txt"), true, 15*time.Second)
		waitStatus(a, true, 15*time.Second)
	})

	t.Run("vault", func(t *testing.T) {
		ctx := context.Background()
		sp, err := ca.CreateVault(ctx, "Private", "vault password")
		if err != nil {
			t.Fatal(err)
		}
		dir := vault(t, ca).Folder
		waitStatus(dir+" (locked).lnk", true, 30*time.Second)
		for range 2 {
			if _, err := ca.UnlockVault(ctx, nil, sp.ID, "vault password"); err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(dir, "in", "new.txt"), random(100))
			waitStatus(filepath.Join(dir, "in", "new.txt"), true, 30*time.Second)
			waitStatus(dir, true, 15*time.Second)
			// Placeholders must go like ordinary files.
			if left, err := ca.LockVaults(ctx); err != nil || left != 0 {
				t.Fatalf("lock: %d files left, %v", left, err)
			}
			if _, err := os.Stat(dir); err == nil {
				t.Fatal("the vault's folder is still there")
			}
		}
		if !onServer(t, ca, 0)["old.txt"] {
			t.Fatal("other files were deleted")
		}
	})
}
