package core

import (
	"runtime"
	"testing"

	"go-clouddrive/internal/client/platform"
)

func TestDeviceKey(t *testing.T) {
	k := deviceKey("m1", "cfg", "alice")
	if len(k) != 64 || k != deviceKey("m1", "cfg", "alice") {
		t.Fatalf("not a stable SHA-256: %q", k)
	}
	for _, other := range []string{deviceKey("m2", "cfg", "alice"), deviceKey("m1", "cfg2", "alice"), deviceKey("m1", "cfg", "bob")} {
		if other == k {
			t.Error("another computer, folder or user gave the same key")
		}
	}
	if deviceKey("", "cfg", "alice") != "" {
		t.Error("no machine ID must give no key")
	}
	if runtime.GOOS != "darwin" && platform.MachineID() == "" {
		t.Error("no machine ID on this computer")
	}
}
