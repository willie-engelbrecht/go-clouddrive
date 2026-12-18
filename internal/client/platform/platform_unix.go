//go:build !windows

package platform

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
)

// SupportsDriveLetters reports whether MapDrive assigns drive letters.
const SupportsDriveLetters = false

// FreeDriveLetters is empty: Linux and macOS use the sync folder path as
// the mount point.
func FreeDriveLetters() []string { return nil }

// MapDrive is a no-op: the sync folder itself is the mount point.
func MapDrive(root, preferred, last, iconPath string) (string, error) { return root, nil }

func UnmapDrive(string) {}

const (
	desktopName = "go-clouddrive.desktop"
	agentLabel  = "com.go-clouddrive.client"
)

func autostartPath() string {
	home, _ := os.UserHomeDir()
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "LaunchAgents", agentLabel+".plist")
	}
	cfg, err := os.UserConfigDir()
	if err != nil {
		cfg = filepath.Join(home, ".config")
	}
	return filepath.Join(cfg, "autostart", desktopName)
}

// SetAutoStart registers (or removes) the client to start at login: an XDG
// autostart entry on Linux, a LaunchAgent on macOS.
func SetAutoStart(enable bool) error {
	p := autostartPath()
	if !enable {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	var content string
	if runtime.GOOS == "darwin" {
		content = fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>%s</string>
  <key>ProgramArguments</key><array><string>%s</string></array>
  <key>RunAtLoad</key><true/>
  <key>ProcessType</key><string>Interactive</string>
</dict>
</plist>
`, agentLabel, exe)
	} else {
		content = fmt.Sprintf(`[Desktop Entry]
Type=Application
Name=Go-CloudDrive
Comment=Keep your files in sync
Exec="%s"
Icon=go-clouddrive
Terminal=false
X-GNOME-Autostart-enabled=true
`, exe)
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	return os.WriteFile(p, []byte(content), 0o644)
}

func AutoStartEnabled() bool {
	_, err := os.Stat(autostartPath())
	return err == nil
}

// OpenFolder shows a folder in the file manager.
func OpenFolder(path string) error {
	if runtime.GOOS == "darwin" {
		return exec.Command("open", path).Start()
	}
	return exec.Command("xdg-open", path).Start()
}
