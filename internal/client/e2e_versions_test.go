package client_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestVersionsAndTrash edits and deletes files on A, then restores an
// earlier version and a deleted file; both reach B. Expired versions are
// purged and their blobs released.
func TestVersionsAndTrash(t *testing.T) {
	ctx := context.Background()
	srv, url := startServer(t)
	if _, err := srv.Store.CreateUser(ctx, "e2e", "user", 0); err != nil {
		t.Fatal(err)
	}
	ca, a := newClient(t, srv, url, "A")
	_, b := newClient(t, srv, url, "B")
	api := ca.API()
	spaces, err := api.Spaces(ctx)
	if err != nil {
		t.Fatal(err)
	}
	sid := spaces[0].ID

	write(t, filepath.Join(a, "doc.txt"), []byte("first"))
	waitSame(t, a, b, 30*time.Second)
	write(t, filepath.Join(a, "doc.txt"), []byte("second, longer"))
	waitSame(t, a, b, 30*time.Second)
	write(t, filepath.Join(a, "dir", "gone.txt"), []byte("to be deleted"))
	waitSame(t, a, b, 30*time.Second)
	os.RemoveAll(filepath.Join(a, "dir"))
	waitSame(t, a, b, 30*time.Second)

	t.Run("version history", func(t *testing.T) {
		vs, err := api.Versions(ctx, sid, "doc.txt")
		if err != nil {
			t.Fatal(err)
		}
		if len(vs) != 1 || vs[0].Size != int64(len("first")) || vs[0].Deleted || vs[0].Device == "" {
			t.Fatalf("versions: %+v", vs)
		}
		if _, err := api.Restore(ctx, sid, vs[0].ID, ""); err != nil {
			t.Fatal(err)
		}
		waitFile(t, filepath.Join(b, "doc.txt"), "first")
		// The replaced content became a version too: the restore can be undone.
		if vs, _ := api.Versions(ctx, sid, "doc.txt"); len(vs) != 2 || vs[0].Size != int64(len("second, longer")) {
			t.Fatalf("after restore: %+v", vs)
		}
	})

	t.Run("trash", func(t *testing.T) {
		tr, err := api.Trash(ctx, sid, "GONE")
		if err != nil {
			t.Fatal(err)
		}
		if len(tr) != 1 || tr[0].Path != "dir/gone.txt" || !tr[0].Deleted {
			t.Fatalf("trash: %+v", tr)
		}
		if _, err := api.Restore(ctx, sid, tr[0].ID, ""); err != nil {
			t.Fatal(err)
		}
		waitFile(t, filepath.Join(b, "dir", "gone.txt"), "to be deleted")
		if tr, _ := api.Trash(ctx, sid, ""); len(tr) != 0 {
			t.Fatalf("restored file still in the trash: %+v", tr)
		}
	})

	t.Run("purge releases blobs", func(t *testing.T) {
		n, err := srv.Store.PurgeVersions(ctx, time.Now().Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		if n < 3 {
			t.Fatalf("purged %d versions, want at least 3", n)
		}
		// Live files keep their blobs: B can still download everything.
		var dead int
		srv.Store.DB.QueryRow(`SELECT COUNT(*) FROM blobs b JOIN files f ON f.blob_id=b.id WHERE f.deleted=0 AND b.deleted_at IS NOT NULL`).Scan(&dead)
		if dead != 0 {
			t.Fatalf("%d live files lost their blob", dead)
		}
		var kept int
		srv.Store.DB.QueryRow(`SELECT COUNT(*) FROM blobs WHERE deleted_at IS NULL`).Scan(&kept)
		var live int
		srv.Store.DB.QueryRow(`SELECT COUNT(DISTINCT blob_id) FROM files WHERE deleted=0 AND blob_id IS NOT NULL`).Scan(&live)
		if kept != live {
			t.Fatalf("%d blobs kept, %d used by live files", kept, live)
		}
	})
}

// waitFile waits until path holds want.
func waitFile(t *testing.T, path, want string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		got, _ := os.ReadFile(path)
		if string(got) == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s holds %q, want %q", path, got, want)
		}
		time.Sleep(200 * time.Millisecond)
	}
}
