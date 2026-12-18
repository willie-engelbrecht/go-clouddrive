package platform

import (
	"os/exec"
	"testing"

	"golang.org/x/sys/windows"
)

func TestRemoveLegacyDrive(t *testing.T) {
	used, _ := windows.GetLogicalDrives()
	letter := ""
	for c := 'Y'; c >= 'D'; c-- {
		if used&(1<<uint(c-'A')) == 0 {
			letter = string(c) + ":"
			break
		}
	}
	if letter == "" {
		t.Skip("no free drive letter")
	}
	root, other := t.TempDir(), t.TempDir()
	if out, err := exec.Command("subst", letter, other).CombinedOutput(); err != nil {
		t.Fatalf("subst: %v %s", err, out)
	}
	defer exec.Command("subst", letter, "/D").Run()

	// A letter that points to another folder is left alone.
	RemoveLegacyDrive(letter, root)
	if _, ok := substMappings()[letter]; !ok {
		t.Fatal("removed a drive that is not ours")
	}
	RemoveLegacyDrive(letter, other)
	if _, ok := substMappings()[letter]; ok {
		t.Fatal("legacy drive still mapped")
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
