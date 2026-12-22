//go:build !windows

package platform

import (
	"os"
	"strings"
)

// MachineID returns a stable ID of this computer (systemd's machine ID), or
// "" if there is none (macOS).
func MachineID() string {
	for _, f := range []string{"/etc/machine-id", "/var/lib/dbus/machine-id"} {
		if b, err := os.ReadFile(f); err == nil && strings.TrimSpace(string(b)) != "" {
			return strings.TrimSpace(string(b))
		}
	}
	return ""
}
