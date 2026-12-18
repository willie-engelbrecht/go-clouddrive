package client_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

// TestIgnoreFile checks that paths named in .gocdignore stay local, and
// that they sync once the rule is removed.
func TestIgnoreFile(t *testing.T) {
	ctx := context.Background()
	srv, url := startServer(t)
	if _, err := srv.Store.CreateUser(ctx, "e2e", "user", 0); err != nil {
		t.Fatal(err)
	}
	ca, a := newClient(t, srv, url, "A")
	_, b := newClient(t, srv, url, "B")

	write(t, filepath.Join(a, ".gocdignore"), []byte("*.log\n/build\n"))
	waitFile(t, filepath.Join(b, ".gocdignore"), "*.log\n/build\n")
	write(t, filepath.Join(a, "app.log"), []byte("log"))
	write(t, filepath.Join(a, "build", "out.bin"), []byte("bin"))
	write(t, filepath.Join(a, "src", "build", "keep.txt"), []byte("kept"))
	write(t, filepath.Join(a, "scratch.tmp"), []byte("built-in rule"))
	waitFile(t, filepath.Join(b, "src", "build", "keep.txt"), "kept")
	time.Sleep(3 * time.Second) // give ignored files time to (wrongly) sync

	onServer := func() map[string]bool {
		spaces, err := ca.API().Spaces(ctx)
		if err != nil {
			t.Fatal(err)
		}
		ch, err := ca.API().Changes(ctx, spaces[0].ID, 0)
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]bool{}
		for _, e := range ch.Entries {
			m[e.Path] = !e.Deleted
		}
		return m
	}
	s := onServer()
	for _, p := range []string{"app.log", "build", "build/out.bin", "scratch.tmp"} {
		if s[p] {
			t.Errorf("ignored %s was uploaded", p)
		}
	}

	// Drop the *.log rule: the log file uploads and reaches B.
	write(t, filepath.Join(a, ".gocdignore"), []byte("/build\n"))
	waitFile(t, filepath.Join(b, "app.log"), "log")
	if onServer()["build/out.bin"] {
		t.Error("build/out.bin was uploaded while still ignored")
	}
}
