package client_test

import (
	"bytes"
	"context"
	"path/filepath"
	"testing"
	"time"
)

// TestCompression: a client compresses what shrinks and stores the rest as
// it is, other clients read both, and files uploaded before compression are
// converted in place by a client, without a version and without another
// client downloading them again.
func TestCompression(t *testing.T) {
	srv, url := startServer(t)
	ctx := context.Background()
	if _, err := srv.Store.CreateUser(ctx, "e2e", "user", 0); err != nil {
		t.Fatal(err)
	}
	a, dirA := newClient(t, srv, url, "A")
	text := bytes.Repeat([]byte("Every line of this report says the same thing.\n"), 40000) // 1.9 MB
	write(t, filepath.Join(dirA, "report.txt"), text)
	write(t, filepath.Join(dirA, "photo.jpg"), random(300_000))

	type row struct {
		size, stored int64
		compression  int
		version      int64
	}
	get := func(p string) row {
		var r row
		srv.Store.DB.QueryRow(`SELECT size, cipher_size, compression, version FROM files WHERE path=? AND deleted=0`, p).
			Scan(&r.size, &r.stored, &r.compression, &r.version)
		return r
	}
	waitFor := func(what string, ok func() bool) {
		t.Helper()
		for deadline := time.Now().Add(60 * time.Second); !ok(); time.Sleep(200 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s", what)
			}
		}
	}
	waitFor("uploads", func() bool { return get("report.txt").version > 0 && get("photo.jpg").version > 0 })
	rep, ph := get("report.txt"), get("photo.jpg")
	if rep.compression != 1 || rep.stored*10 > rep.size || ph.compression != 2 || ph.stored < ph.size {
		t.Fatalf("stored: report %+v, photo %+v", rep, ph)
	}
	for _, r := range a.State.History(10) {
		if r.Path == "report.txt" && (r.Sent != rep.stored || r.Bytes != rep.size) {
			t.Errorf("history of report.txt: %+v", r)
		}
	}

	b, dirB := newClient(t, srv, url, "B")
	waitSame(t, dirA, dirB, 60*time.Second)
	downloads := func() int {
		n := 0
		for _, r := range b.State.History(100) {
			if !r.Up {
				n++
			}
		}
		return n
	}
	before := downloads()

	// As if both came from a client before compression.
	if _, err := srv.Store.DB.Exec(`UPDATE files SET compression=0 WHERE path IN ('report.txt', 'photo.jpg')`); err != nil {
		t.Fatal(err)
	}
	_, dirC := newClient(t, srv, url, "C") // converts at start
	waitFor("conversion", func() bool { return get("report.txt").compression == 1 && get("photo.jpg").compression == 2 })
	if r := get("report.txt"); r.version != rep.version+1 || r.stored*10 > r.size {
		t.Errorf("converted report: %+v", r)
	}
	var versions int
	srv.Store.DB.QueryRow(`SELECT COUNT(*) FROM file_versions`).Scan(&versions)
	if versions != 0 {
		t.Errorf("the conversion kept %d versions", versions)
	}
	waitSame(t, dirA, dirC, 60*time.Second)
	waitSame(t, dirA, dirB, 10*time.Second)
	time.Sleep(3 * time.Second) // B sees the new versions
	if n := downloads(); n != before {
		t.Errorf("B downloaded %d more files after the conversion; the content did not change", n-before)
	}
}
