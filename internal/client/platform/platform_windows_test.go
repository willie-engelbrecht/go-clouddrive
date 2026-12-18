package platform

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMapDriveAutomaticLetter(t *testing.T) {
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, "hello.txt"), []byte("hi"), 0o644)

	free := FreeDriveLetters()
	if len(free) == 0 {
		t.Skip("no free drive letter")
	}
	letter, err := MapDrive(root, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer UnmapDrive(letter)
	if !strings.EqualFold(letter, free[0]) {
		t.Errorf("got %s, want first free letter %s", letter, free[0])
	}
	b, err := os.ReadFile(letter + `\hello.txt`)
	if err != nil || string(b) != "hi" {
		t.Fatalf("file not visible through %s: %v", letter, err)
	}
	// Writing through the drive lands in the sync folder.
	os.WriteFile(letter+`\via-drive.txt`, []byte("x"), 0o644)
	if _, err := os.Stat(filepath.Join(root, "via-drive.txt")); err != nil {
		t.Fatal("write through drive letter not in folder")
	}
	// Mapping again reuses the existing letter.
	again, err := MapDrive(root, "", "", "")
	if err != nil || again != letter {
		t.Fatalf("remap: got %s %v, want %s", again, err, letter)
	}
	// A preferred letter that is taken is refused.
	if _, err := MapDrive(t.TempDir(), "C:", "", ""); err == nil {
		t.Fatal("mapping onto C: should fail")
	}
}

func TestAutoStartToggle(t *testing.T) {
	if AutoStartEnabled() {
		t.Skip("autostart already enabled for this user; not touching it")
	}
	if err := SetAutoStart(true); err != nil {
		t.Fatal(err)
	}
	if !AutoStartEnabled() {
		t.Error("autostart not enabled after SetAutoStart(true)")
	}
	if err := SetAutoStart(false); err != nil {
		t.Fatal(err)
	}
	if AutoStartEnabled() {
		t.Error("autostart still enabled after SetAutoStart(false)")
	}
}
