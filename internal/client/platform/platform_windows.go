// Package platform holds the OS integration of the client: starting at
// login and opening folders.
package platform

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/windows/registry"
)

const (
	runKey   = `Software\Microsoft\Windows\CurrentVersion\Run`
	runValue = "Go-CloudDrive"
	// Per-user drive label and icon that older versions set in Explorer.
	driveKey = `Software\Classes\Applications\Explorer.exe\Drives\`
)

func hidden(cmd *exec.Cmd) *exec.Cmd {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000} // CREATE_NO_WINDOW
	return cmd
}

// substMappings returns the current subst drives: letter ("Z:") -> folder.
func substMappings() map[string]string {
	out, err := hidden(exec.Command("subst")).Output()
	m := map[string]string{}
	if err != nil {
		return m
	}
	// Lines look like: Z:\: => C:\Users\me\GoCloudDrive
	for _, line := range strings.Split(string(out), "\n") {
		left, right, ok := strings.Cut(strings.TrimSpace(line), "=>")
		if !ok || len(left) < 2 {
			continue
		}
		m[strings.ToUpper(left[:2])] = strings.TrimSpace(right)
	}
	return m
}

// RemoveLegacyDrive removes the drive letter (e.g. "Z:") that older
// versions mapped to root with subst, and its Explorer label. A letter
// that now points elsewhere is left alone.
func RemoveLegacyDrive(letter, root string) {
	l := strings.ToUpper(letter)
	if len(l) != 2 {
		return
	}
	if target, ok := substMappings()[l]; ok && strings.EqualFold(filepath.Clean(target), filepath.Clean(root)) {
		hidden(exec.Command("subst", l, "/D")).Run()
	}
	registry.DeleteKey(registry.CURRENT_USER, driveKey+l[:1]+`\DefaultLabel`)
	registry.DeleteKey(registry.CURRENT_USER, driveKey+l[:1]+`\DefaultIcon`)
	registry.DeleteKey(registry.CURRENT_USER, driveKey+l[:1])
}

// SetAutoStart registers (or removes) the client to start at login.
func SetAutoStart(enable bool) error {
	k, _, err := registry.CreateKey(registry.CURRENT_USER, runKey, registry.SET_VALUE|registry.QUERY_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	if !enable {
		if err := k.DeleteValue(runValue); err != nil && !errors.Is(err, registry.ErrNotExist) {
			return err
		}
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	return k.SetStringValue(runValue, `"`+exe+`"`)
}

func AutoStartEnabled() bool {
	k, err := registry.OpenKey(registry.CURRENT_USER, runKey, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	defer k.Close()
	_, _, err = k.GetStringValue(runValue)
	return err == nil
}

// OpenFolder shows a folder in Explorer.
func OpenFolder(path string) error {
	return exec.Command("explorer.exe", path).Start()
}
