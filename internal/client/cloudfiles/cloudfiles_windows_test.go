package cloudfiles

import (
	"os"
	"path/filepath"
	"testing"
)

// TestMarkStatus registers a temporary sync root (under a test account, so
// a real registration is left alone), marks items and reads them back.
func TestMarkStatus(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "a.txt")
	dir := filepath.Join(root, "sub")
	os.WriteFile(file, []byte("hello"), 0o644)
	os.Mkdir(dir, 0o755)
	ro := filepath.Join(dir, "readonly.txt")
	os.WriteFile(ro, []byte("x"), 0o444)

	if err := Register("test", "Go-CloudDrive (test)", root, ""); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := Unregister("test"); err != nil {
			t.Error(err)
		}
		if Registered("test", root) {
			t.Error("still registered after Unregister")
		}
	})
	if !Registered("test", root) {
		t.Fatal("not registered")
	}
	if err := Register("test", "Go-CloudDrive (test)", root, ""); err != nil {
		t.Fatal("registering again:", err)
	}

	p, err := Connect(root)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	check := func(path string, want bool) {
		t.Helper()
		st, err := StatusOf(path)
		if err != nil {
			t.Fatal(err)
		}
		if !st.Placeholder || !st.Pinned || st.InSync != want {
			t.Errorf("%s: %+v, want placeholder, pinned, in sync = %v", filepath.Base(path), st, want)
		}
	}
	for _, path := range []string{file, dir, ro} {
		if err := p.Mark(path, true); err != nil {
			t.Fatal(err)
		}
		check(path, true)
	}
	if err := p.Mark(file, false); err != nil {
		t.Fatal(err)
	}
	check(file, false)
	if err := p.Mark(file, false); err != nil { // unchanged: no-op
		t.Fatal(err)
	}
	if err := p.Mark(file, true); err != nil {
		t.Fatal(err)
	}
	check(file, true)

	// Editing a synced file makes Windows mark it pending by itself.
	if err := os.WriteFile(file, []byte("edited"), 0o644); err != nil {
		t.Fatal(err)
	}
	check(file, false)
	if b, _ := os.ReadFile(file); string(b) != "edited" {
		t.Errorf("content after edit: %q", b)
	}

	// Placeholders can still be renamed and moved out of the folder.
	if err := os.Rename(file, filepath.Join(dir, "moved.txt")); err != nil {
		t.Fatal("rename:", err)
	}
	out := filepath.Join(t.TempDir(), "out.txt")
	if err := os.Rename(filepath.Join(dir, "moved.txt"), out); err != nil {
		t.Fatal("move out of sync root:", err)
	}
	if b, err := os.ReadFile(out); err != nil || string(b) != "edited" {
		t.Errorf("moved-out file: %q %v", b, err)
	}
}
