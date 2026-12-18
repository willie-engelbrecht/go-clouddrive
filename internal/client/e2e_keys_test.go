package client_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"go-clouddrive/internal/server/db"
	"go-clouddrive/internal/shared/proto"
)

// TestChangePassphraseReencrypt changes the passphrase on device A with
// re-encryption, then checks that every file moves to the new key, that B
// unlocks with the new passphrase without downloading its files again, and
// that syncing goes on in both directions.
func TestChangePassphraseReencrypt(t *testing.T) {
	ctx := context.Background()
	srv, url := startServer(t)
	u, err := srv.Store.CreateUser(ctx, "e2e", "user", 0)
	if err != nil {
		t.Fatal(err)
	}
	ca, a := newClient(t, srv, url, "A")
	cb, b := newClient(t, srv, url, "B")
	for i := range 20 {
		write(t, filepath.Join(a, "docs", fmt.Sprintf("f%02d.txt", i)), random(i*331))
	}
	write(t, filepath.Join(a, "big.bin"), random(3<<20+17))
	waitSame(t, a, b, 60*time.Second)

	before, err := srv.Store.GetKeys(ctx, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	downA := ca.Stats.FilesDown.Load()
	if _, err := ca.ChangePassphrase(ctx, nil, "a brand new passphrase", true); err != nil {
		t.Fatal(err)
	}

	t.Run("old epoch is rejected", func(t *testing.T) {
		err := srv.Store.ChangeKeys(ctx, u.ID, &proto.KeyChange{Epoch: before.Epoch, Salt: []byte("s"), WrappedMasterKey: []byte("k")})
		if !errors.Is(err, db.ErrConflict) {
			t.Fatalf("got %v, want ErrConflict", err)
		}
	})

	var sid int64
	deadline := time.Now().Add(90 * time.Second)
	for {
		k, err := srv.Store.GetKeys(ctx, u.ID)
		if err != nil {
			t.Fatal(err)
		}
		for id, v := range k.CurrentVersions {
			sid = id
			if v != 2 {
				t.Fatalf("space key version %d, want 2", v)
			}
		}
		if len(k.OldFiles) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("still %v files under the old key", k.OldFiles)
		}
		time.Sleep(500 * time.Millisecond)
	}

	t.Run("dropping a key in use is rejected", func(t *testing.T) {
		k, _ := srv.Store.GetKeys(ctx, u.ID)
		err := srv.Store.ChangeKeys(ctx, u.ID, &proto.KeyChange{Epoch: k.Epoch, Salt: []byte("s"), WrappedMasterKey: []byte("k"),
			SpaceKeys: map[int64]map[int64][]byte{}})
		if !errors.Is(err, db.ErrBadKeyChange) {
			t.Fatalf("got %v, want ErrBadKeyChange", err)
		}
	})

	t.Run("other device unlocks with the new passphrase", func(t *testing.T) {
		down := cb.Stats.FilesDown.Load()
		if _, err := cb.CheckKeys(ctx, autoPrompt{"e2e passphrase"}); err == nil {
			t.Fatal("the old passphrase still unlocked the new keys")
		}
		if _, err := cb.CheckKeys(ctx, autoPrompt{"a brand new passphrase"}); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(a, "docs", "f01.txt"), []byte("edited on A after the change"))
		write(t, filepath.Join(b, "from-b.txt"), []byte("new on B"))
		waitSame(t, a, b, 60*time.Second)
		if n := cb.Stats.FilesDown.Load() - down; n != 1 {
			t.Errorf("B downloaded %d files, want 1 (the edit): re-encrypted files must not be fetched again", n)
		}
		if n := ca.Stats.FilesDown.Load() - downA; n != 1 {
			t.Errorf("A downloaded %d files, want 1 (B's new file)", n)
		}
	})

	t.Run("old key is pruned", func(t *testing.T) {
		n, err := srv.Store.PruneSpaceKeys(ctx)
		if err != nil {
			t.Fatal(err)
		}
		k, _ := srv.Store.GetKeys(ctx, u.ID)
		if n != 1 || len(k.SpaceKeyVersions[sid]) != 1 || k.SpaceKeyVersions[sid][2] == nil {
			t.Fatalf("pruned %d, versions left %d", n, len(k.SpaceKeyVersions[sid]))
		}
	})
}
