package client_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// TestSelectiveSync excludes a folder on B: its synced copies go, an
// unsynced change stays, nothing is deleted on the server or on A, and
// including the folder again brings the files back.
func TestSelectiveSync(t *testing.T) {
	ctx := context.Background()
	srv, url := startServer(t)
	if _, err := srv.Store.CreateUser(ctx, "e2e", "user", 0); err != nil {
		t.Fatal(err)
	}
	_, a := newClient(t, srv, url, "A")
	cb, b := newClient(t, srv, url, "B")
	write(t, filepath.Join(a, "Photos", "2024", "one.jpg"), []byte("one"))
	write(t, filepath.Join(a, "Photos", "two.jpg"), []byte("two"))
	write(t, filepath.Join(a, "Docs", "doc.txt"), []byte("doc"))
	waitSame(t, a, b, 30*time.Second)
	if got := cb.TopFolders(); !slices.Equal(got, []string{"Docs", "Photos"}) {
		t.Fatalf("top folders: %v", got)
	}

	// Edited while B is stopped, so the edit is not synced when excluded.
	cb.Stop()
	write(t, filepath.Join(b, "Photos", "two.jpg"), []byte("edited on B"))
	if err := cb.SetExcluded([]string{"Photos"}); err != nil {
		t.Fatal(err)
	}
	if err := cb.Start(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(b, "Photos", "2024")); !os.IsNotExist(err) {
		t.Fatalf("excluded folder still here: %v", err)
	}
	waitFile(t, filepath.Join(b, "Photos", "two.jpg"), "edited on B")

	write(t, filepath.Join(a, "Photos", "three.jpg"), []byte("three"))
	write(t, filepath.Join(a, "Docs", "later.txt"), []byte("later"))
	waitFile(t, filepath.Join(b, "Docs", "later.txt"), "later")
	time.Sleep(3 * time.Second)
	if _, err := os.Stat(filepath.Join(b, "Photos", "three.jpg")); !os.IsNotExist(err) {
		t.Fatal("a file in an excluded folder was downloaded")
	}
	waitFile(t, filepath.Join(a, "Photos", "2024", "one.jpg"), "one")
	waitFile(t, filepath.Join(a, "Photos", "two.jpg"), "two")

	if err := cb.SetExcluded(nil); err != nil {
		t.Fatal(err)
	}
	waitFile(t, filepath.Join(b, "Photos", "2024", "one.jpg"), "one")
	waitFile(t, filepath.Join(b, "Photos", "three.jpg"), "three")
	snap := waitSame(t, a, b, 60*time.Second)
	// Both versions of the file edited on B survive.
	n := 0
	for p := range snap {
		if ok, _ := filepath.Match("Photos/two*.jpg", p); ok {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("want the file and a conflict copy, got %v", snap)
	}
}
