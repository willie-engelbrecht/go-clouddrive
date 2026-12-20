//go:build !windows

package platform

import (
	"errors"
	"time"
)

// IdleTime returns how long ago the keyboard or mouse was last used; ok is
// false where that cannot be told.
func IdleTime() (idle time.Duration, ok bool) { return 0, false }

// ScreenLocked reports whether the user's session is locked (Windows only).
func ScreenLocked() bool { return false }

// AllowForeground is a no-op: only Windows needs it.
func AllowForeground() {}

// WriteVaultShortcut is for Windows only: Linux file managers do not start
// programs from a file in a folder.
func WriteVaultShortcut(path, cfgDir string, vault int64) (string, error) {
	return "", errors.ErrUnsupported
}
