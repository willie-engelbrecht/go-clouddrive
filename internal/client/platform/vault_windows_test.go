package platform

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestVaultShortcut(t *testing.T) {
	name, err := WriteVaultShortcut(filepath.Join(t.TempDir(), "Ünï vault (locked)"), `C:\cfg dir`, 42)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(name, "(locked).lnk") {
		t.Fatalf("name %q", name)
	}
	// Read it back the way Explorer does.
	ps := `$i=(New-Object -ComObject Shell.Application).Namespace('` + filepath.Dir(name) + `').Items() | Select-Object -First 1; $l=$i.GetLink; $l.Path; $l.Arguments`
	out, err := exec.Command("powershell.exe", "-NoProfile", "-Command", ps).CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if s := string(out); !strings.Contains(s, ".exe") || !strings.Contains(s, `--config-dir "C:\cfg dir" open-vault 42`) {
		t.Fatalf("shortcut opens %q", s)
	}
	if _, ok := IdleTime(); !ok {
		t.Error("idle time unknown")
	}
	t.Log("screen locked:", ScreenLocked())
}
