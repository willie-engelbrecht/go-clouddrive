package client_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"go-clouddrive/internal/client/apiclient"
	"go-clouddrive/internal/client/core"
)

func vault(t *testing.T, c *core.Client) core.Vault {
	t.Helper()
	eventually(t, "the vault is listed", func() bool { return len(c.Vaults()) == 1 })
	return c.Vaults()[0]
}

// TestVault checks that a locked vault leaves nothing readable on the
// device or the server, that locking never deletes files on the server or
// loses changes, and who can open a vault.
func TestVault(t *testing.T) {
	ctx := context.Background()
	srv, url := startServer(t)
	for _, u := range []string{"alice", "bob"} {
		if _, err := srv.Store.CreateUser(ctx, u, "user", 0); err != nil {
			t.Fatal(err)
		}
	}
	start := func(user, name string) (*core.Client, string) {
		c, dir, err := signIn(t, srv, url, user, name, autoPrompt{user + "'s passphrase"})
		if err != nil {
			t.Fatal(err)
		}
		return c, dir
	}
	ca, a := start("alice", "A1")
	recovery := lastRecoveryKey
	cb, _ := start("alice", "A2")
	bob, _ := start("bob", "B")
	write(t, filepath.Join(a, "ordinary.txt"), []byte("not in the vault"))

	const pw, pw2 = "vault password", "another password"
	unlock := func(c *core.Client, password string) (bool, error) {
		t.Helper()
		return c.UnlockVault(ctx, nil, vault(t, c).ID, password)
	}
	mustUnlock := func(c *core.Client, password string) {
		t.Helper()
		if _, err := unlock(c, password); err != nil {
			t.Fatal(err)
		}
	}
	lock := func(c *core.Client, want int) {
		t.Helper()
		lctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if left, err := c.LockVaults(lctx); err != nil || left != want {
			t.Fatalf("lock: %d files left, want %d (%v)", left, want, err)
		}
	}

	if _, err := ca.CreateVault(ctx, "Private", "short"); err == nil {
		t.Fatal("a short password was accepted")
	}
	sp, err := ca.CreateVault(ctx, "Private", pw)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(a, "Vaults", "Private")
	if v := vault(t, ca); v.Unlocked || v.Folder != dir {
		t.Fatalf("new vault: %+v", v)
	}
	if _, err := os.Stat(dir); err == nil {
		t.Fatal("a locked vault has a folder")
	}
	if runtime.GOOS == "windows" {
		if _, err := os.Stat(dir + " (locked).lnk"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := unlock(ca, "wrong password"); !errors.Is(err, core.ErrWrongVaultPassword) {
		t.Fatalf("wrong password: %v", err)
	}
	mustUnlock(ca, pw)
	if _, err := os.Stat(dir + " (locked).lnk"); err == nil {
		t.Fatal("the shortcut of an unlocked vault is still there")
	}
	secret := filepath.Join(dir, "Letters", "topsecretname.txt")
	write(t, secret, []byte("dear diary"))
	for i := range 20 {
		write(t, filepath.Join(dir, "many", fmt.Sprintf("f%d.txt", i)), random(i*100))
	}
	before := snapshot(dir)

	t.Run("locking removes the local files only", func(t *testing.T) {
		lock(ca, 0)
		if _, err := os.Stat(dir); err == nil {
			t.Fatal("the folder is still there")
		}
		time.Sleep(4 * time.Second) // a watcher would have reported deletions by now
		mustUnlock(ca, pw)
		eventually(t, "the files come back", func() bool { return fmt.Sprint(snapshot(dir)) == fmt.Sprint(before) })
	})

	t.Run("names are hidden", func(t *testing.T) {
		ids := map[int64]bool{sp.ID: true, ca.Spaces()[0].ID: true, ca.Spaces()[1].ID: true}
		plain, err := apiclient.New(url, "") // the server's view: no vault key
		if err != nil {
			t.Fatal(err)
		}
		plain.SetSession(ca.API().Session())
		n := 0
		for id := range ids {
			ch, err := plain.Changes(ctx, id, 0)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range ch.Entries {
				n++
				if strings.Contains(e.Path, "topsecret") || strings.Contains(e.Path, "Letters") || strings.Contains(e.Path, "Private") {
					t.Errorf("the server sees %q", e.Path)
				}
			}
		}
		if n < 22 {
			t.Fatalf("only %d entries", n)
		}
		for _, r := range ca.State.History(1000) {
			if strings.Contains(r.Path, "topsecret") {
				t.Errorf("the history names %q", r.Path)
			}
		}
		log, _ := os.ReadFile(filepath.Join(filepath.Dir(a), "log.txt"))
		if bytes.Contains(log, []byte("topsecret")) || bytes.Contains(log, []byte("Letters")) {
			t.Error("the log names files in the vault")
		}
	})

	t.Run("second device", func(t *testing.T) {
		folder := vault(t, cb).Folder
		if _, err := os.Stat(folder); err == nil {
			t.Fatal("the locked vault has files on the other device")
		}
		mustUnlock(cb, pw)
		waitFile(t, filepath.Join(folder, "Letters", "topsecretname.txt"), "dear diary")
		if err := os.Rename(filepath.Join(folder, "Letters"), filepath.Join(folder, "Post")); err != nil {
			t.Fatal(err)
		}
		waitFile(t, filepath.Join(dir, "Post", "topsecretname.txt"), "dear diary")
		eventually(t, "the old folder goes", func() bool { _, err := os.Stat(filepath.Join(dir, "Letters")); return err != nil })
	})
	secret = filepath.Join(dir, "Post", "topsecretname.txt")

	t.Run("changes that cannot upload are kept", func(t *testing.T) {
		ca.SetPaused(true)
		write(t, secret, []byte("edited while paused"))
		write(t, filepath.Join(dir, "new.txt"), []byte("new while paused"))
		lock(ca, 2)
		if got := snapshot(dir); len(got) != 3 { // Post/, the edited file, new.txt
			t.Fatalf("left behind: %v", got)
		}
		if _, err := unlock(ca, pw); err == nil {
			t.Fatal("unlocked while paused")
		}
		ca.SetPaused(false)
		mustUnlock(ca, pw)
		folder := vault(t, cb).Folder
		waitFile(t, filepath.Join(folder, "Post", "topsecretname.txt"), "edited while paused")
		waitFile(t, filepath.Join(folder, "new.txt"), "new while paused")
		eventually(t, "all files are back", func() bool { return len(snapshot(dir)) == len(before)+1 })
		for p := range snapshot(dir) {
			if strings.Contains(p, "conflict") {
				t.Errorf("a conflict copy was made: %s", p)
			}
		}
	})

	t.Run("shared vault", func(t *testing.T) {
		lock(ca, 0) // inviting works while it is locked
		if err := ca.Invite(ctx, sp.ID, "bob", "editor"); err != nil {
			t.Fatal(err)
		}
		if _, err := unlock(bob, "bob's passphrase"); !errors.Is(err, core.ErrWrongVaultPassword) {
			t.Fatalf("bob without the password: %v", err)
		}
		mustUnlock(bob, pw)
		folder := vault(t, bob).Folder
		waitFile(t, filepath.Join(folder, "new.txt"), "new while paused")
		write(t, filepath.Join(folder, "bob.txt"), []byte("from bob"))
		lock(bob, 0)
		mustUnlock(ca, pw)
		waitFile(t, filepath.Join(dir, "bob.txt"), "from bob")
	})

	t.Run("new password", func(t *testing.T) {
		if err := bob.ChangeVaultPassword(ctx, nil, sp.ID, pw, pw2); apiclient.StatusOf(err) != http.StatusForbidden {
			t.Fatalf("a member changed the password: %v", err)
		}
		if err := ca.ChangeVaultPassword(ctx, nil, sp.ID, "wrong password", pw2); !errors.Is(err, core.ErrWrongVaultPassword) {
			t.Fatalf("changed without the password: %v", err)
		}
		if err := ca.ChangeVaultPassword(ctx, nil, sp.ID, pw, pw2); err != nil {
			t.Fatal(err)
		}
		if _, err := unlock(bob, pw); !errors.Is(err, core.ErrWrongVaultPassword) {
			t.Fatalf("the old password: %v", err)
		}
		mustUnlock(bob, pw2)
		lock(bob, 0)
	})

	t.Run("recovery key", func(t *testing.T) {
		lock(ca, 0)
		if via, err := unlock(ca, strings.ToLower(recovery)); err != nil || !via {
			t.Fatalf("recovery key: %v %v", via, err)
		}
		waitFile(t, secret, "edited while paused")
		lock(ca, 0)
		// A new passphrase makes a new recovery key and must not touch the
		// vault's password.
		next, err := ca.ChangePassphrase(ctx, nil, "alice's new passphrase", true)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := unlock(ca, next); err == nil || !strings.Contains(err.Error(), "previous") {
			t.Fatalf("new recovery key before unlocking once: %v", err)
		}
		mustUnlock(ca, pw2)
		lock(ca, 0)
		if via, err := unlock(ca, next); err != nil || !via {
			t.Fatalf("new recovery key: %v %v", via, err)
		}
		lock(ca, 0)
		if _, err := unlock(ca, recovery); err == nil {
			t.Fatal("the old recovery key still opens the vault")
		}
		// Forgot the password: set a new one with the recovery key.
		if err := ca.ChangeVaultPassword(ctx, nil, sp.ID, next, pw); err != nil {
			t.Fatal(err)
		}
		mustUnlock(ca, pw)
		waitFile(t, secret, "edited while paused")
	})

	t.Run("delete forever", func(t *testing.T) {
		os.Remove(filepath.Join(dir, "new.txt"))
		eventually(t, "the file is in the trash", func() bool {
			vs, err := ca.API().Trash(ctx, sp.ID, "NEW")
			return err == nil && len(vs) == 1 && vs[0].Path == "new.txt"
		})
		vs, _ := ca.API().Trash(ctx, sp.ID, "new")
		if err := bob.API().DeleteForever(ctx, sp.ID, vs[0].ID); apiclient.StatusOf(err) != http.StatusForbidden {
			t.Fatalf("a member deleted for good: %v", err)
		}
		if err := ca.API().DeleteForever(ctx, sp.ID, vs[0].ID); err != nil {
			t.Fatal(err)
		}
		if vs, _ := ca.API().Trash(ctx, sp.ID, "new"); len(vs) != 0 {
			t.Fatalf("still in the trash: %+v", vs)
		}
		if _, err := ca.API().Restore(ctx, sp.ID, vs[0].ID, ""); apiclient.StatusOf(err) != http.StatusNotFound {
			t.Fatalf("restored: %v", err)
		}
	})

	t.Run("signing out removes the files", func(t *testing.T) {
		ca.Logout(ctx)
		if n := len(snapshot(dir)); n != 0 {
			t.Fatalf("%d items left", n)
		}
		if b, err := os.ReadFile(filepath.Join(a, "ordinary.txt")); err != nil || string(b) != "not in the vault" {
			t.Fatal("ordinary files must stay")
		}
	})

	t.Run("removed member", func(t *testing.T) {
		mustUnlock(bob, pw)
		folder := vault(t, bob).Folder
		waitFile(t, filepath.Join(folder, "bob.txt"), "from bob")
		if err := bob.API().LeaveShare(ctx, sp.ID); err != nil {
			t.Fatal(err)
		}
		eventually(t, "the vault's files go", func() bool { _, err := os.Stat(folder); return err != nil && len(bob.Vaults()) == 0 })
		if bob.AnyUnlocked() {
			t.Error("the key is still in memory")
		}
		if _, err := os.Stat(bob.Cfg.SyncDir + " - no longer shared"); err == nil {
			t.Error("readable copies were kept")
		}
	})
}

// TestMissingSyncFolder checks that a sync folder that is gone when the
// client starts (an unplugged drive) is not taken as everything deleted.
func TestMissingSyncFolder(t *testing.T) {
	srv, url := startServer(t)
	if _, err := srv.Store.CreateUser(context.Background(), "e2e", "user", 0); err != nil {
		t.Fatal(err)
	}
	c, dir := newClient(t, srv, url, "A")
	write(t, filepath.Join(dir, "keep.txt"), []byte("keep"))
	eventually(t, "the file uploads", func() bool { return onServer(t, c, 0)["keep.txt"] })
	c.Stop()
	if err := os.Rename(dir, dir+"-unplugged"); err != nil {
		t.Fatal(err)
	}
	if err := c.Start(); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("start without the sync folder: %v", err)
	}
	if !onServer(t, c, 0)["keep.txt"] {
		t.Fatal("the file was deleted on the server")
	}
	if err := os.Rename(dir+"-unplugged", dir); err != nil {
		t.Fatal(err)
	}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
}
