package client_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go-clouddrive/internal/client/core"
	"go-clouddrive/internal/server/backup/s3test"
	"go-clouddrive/internal/server/db"
	"go-clouddrive/internal/shared/gcrypto"
)

// TestVaultRestore restores a vault from a cloud backup: it comes back as a
// second vault that opens with the vault's current password and with the
// recovery key, with the files it had.
func TestVaultRestore(t *testing.T) {
	ctx := context.Background()
	srv, url := startServer(t)
	if _, err := srv.Store.CreateUser(ctx, "alice", "user", 0); err != nil {
		t.Fatal(err)
	}
	c, home, err := signIn(t, srv, url, "alice", "A1", autoPrompt{"alice's passphrase"})
	if err != nil {
		t.Fatal(err)
	}
	recovery := lastRecoveryKey
	const pw, pw2 = "vault password", "another password"
	sp, err := c.CreateVault(ctx, "Private", pw)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.UnlockVault(ctx, nil, sp.ID, pw); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, "Vaults", "Private")
	write(t, filepath.Join(dir, "Letters", "topsecretname.txt"), []byte("dear diary"))
	for i := range 5 {
		write(t, filepath.Join(dir, "many", fmt.Sprintf("f%d.txt", i)), random(i*1000))
	}
	before := snapshot(dir)
	eventually(t, "the vault is uploaded", func() bool {
		var n int
		srv.Store.DB.QueryRow(`SELECT COUNT(*) FROM files WHERE space_id=? AND deleted=0 AND is_dir=0`, sp.ID).Scan(&n)
		return n == 6
	})

	cfg := &db.S3Backup{Enabled: true, Schedule: "daily", Endpoint: s3test.New(t).URL, Region: "x", Bucket: "bkt", Folder: "srv",
		AccessKey: "goodkey", SecretKey: "secret", BackupKey: gcrypto.NewBackupKey(), Keep: 2}
	if err := srv.Store.SaveS3Backup(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if err := srv.S3.Backup(ctx, cfg, false); err != nil {
		t.Fatal(err)
	}
	snaps, err := srv.S3.Snapshots(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	// A new password after the backup: the restored vault takes it.
	if err := c.ChangeVaultPassword(ctx, nil, sp.ID, pw, pw2); err != nil {
		t.Fatal(err)
	}
	msg, err := srv.S3.RestoreFiles(ctx, cfg, snaps[0].Name, sp.ID, "")
	if err != nil || !strings.Contains(msg, "Restored 6 files") {
		t.Fatalf("restore: %s %v", msg, err)
	}

	var restored core.Vault
	eventually(t, "the restored vault is listed", func() bool {
		for _, v := range c.Vaults() {
			if strings.HasPrefix(v.Name, "Private (restored ") {
				restored = v
				return true
			}
		}
		return false
	})
	// The new vault restarts syncing; unlocking waits for that.
	eventually(t, "the restored vault unlocks with the current password", func() bool {
		_, err := c.UnlockVault(ctx, nil, restored.ID, pw2)
		return err == nil
	})
	restored = vaultByID(t, c, restored.ID)
	eventually(t, "the restored files are there", func() bool { return fmt.Sprint(snapshot(restored.Folder)) == fmt.Sprint(before) })

	lctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if _, err := c.LockVaults(lctx); err != nil {
		t.Fatal(err)
	}
	if _, err := c.UnlockVault(ctx, nil, restored.ID, pw); !errors.Is(err, core.ErrWrongVaultPassword) {
		t.Fatalf("the old password: %v", err)
	}
	if via, err := c.UnlockVault(ctx, nil, restored.ID, recovery); err != nil || !via {
		t.Fatalf("recovery key: %v %v", via, err)
	}
	eventually(t, "the files are back with the recovery key", func() bool {
		return fmt.Sprint(snapshot(restored.Folder)) == fmt.Sprint(before)
	})
}

func vaultByID(t *testing.T, c *core.Client, id int64) core.Vault {
	t.Helper()
	for _, v := range c.Vaults() {
		if v.ID == id {
			return v
		}
	}
	t.Fatalf("no vault %d", id)
	return core.Vault{}
}
