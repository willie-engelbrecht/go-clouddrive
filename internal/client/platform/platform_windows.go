// Package platform holds the OS integration of the client: exposing the
// sync folder as a drive, starting at login and opening folders.
package platform

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const (
	runKey   = `Software\Microsoft\Windows\CurrentVersion\Run`
	runValue = "Go-CloudDrive"
	// Per-user drive label and icon shown in Explorer.
	driveKey = `Software\Classes\Applications\Explorer.exe\Drives\`
)

// SupportsDriveLetters reports whether MapDrive assigns drive letters.
const SupportsDriveLetters = true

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

// FreeDriveLetters lists unused drive letters, Z: first (like "net use *").
func FreeDriveLetters() []string {
	used, _ := windows.GetLogicalDrives()
	var out []string
	for c := 'Z'; c >= 'D'; c-- {
		if used&(1<<uint(c-'A')) == 0 {
			out = append(out, string(c)+":")
		}
	}
	return out
}

func sameFolder(a, b string) bool {
	return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
}

// MapDrive exposes root as a drive letter. preferred is the user's choice
// ("" = automatic); last is the letter used before, reused if still free.
// It returns the letter in use, e.g. "Z:".
func MapDrive(root, preferred, last string, iconPath string) (string, error) {
	maps := substMappings()
	for l, target := range maps {
		if sameFolder(target, root) {
			if preferred == "" || strings.EqualFold(preferred, l) {
				setDriveLabel(l, iconPath)
				return l, nil // already mapped (e.g. the client restarted)
			}
			UnmapDrive(l)
		}
	}
	free := FreeDriveLetters()
	isFree := func(l string) bool {
		for _, f := range free {
			if strings.EqualFold(f, l) {
				return true
			}
		}
		return false
	}
	var candidates []string
	if preferred != "" {
		if !isFree(preferred) {
			return "", fmt.Errorf("drive %s is already in use", strings.ToUpper(preferred))
		}
		candidates = []string{preferred}
	} else {
		if last != "" && isFree(last) {
			candidates = append(candidates, last)
		}
		candidates = append(candidates, free...)
	}
	if len(candidates) == 0 {
		return "", errors.New("no free drive letter")
	}
	var lastErr error
	for _, l := range candidates {
		l = strings.ToUpper(l)
		out, err := hidden(exec.Command("subst", l, root)).CombinedOutput()
		if err == nil {
			setDriveLabel(l, iconPath)
			return l, nil
		}
		lastErr = fmt.Errorf("subst %s: %v %s", l, err, strings.TrimSpace(string(out)))
	}
	return "", lastErr
}

// UnmapDrive removes a drive letter created by MapDrive.
func UnmapDrive(letter string) {
	if letter == "" {
		return
	}
	hidden(exec.Command("subst", strings.ToUpper(letter), "/D")).Run()
	registry.DeleteKey(registry.CURRENT_USER, driveKey+strings.TrimSuffix(strings.ToUpper(letter), ":")+`\DefaultLabel`)
	registry.DeleteKey(registry.CURRENT_USER, driveKey+strings.TrimSuffix(strings.ToUpper(letter), ":")+`\DefaultIcon`)
}

// setDriveLabel names the drive "Go-CloudDrive" with our icon in Explorer.
func setDriveLabel(letter, iconPath string) {
	base := driveKey + strings.TrimSuffix(strings.ToUpper(letter), ":")
	if k, _, err := registry.CreateKey(registry.CURRENT_USER, base+`\DefaultLabel`, registry.SET_VALUE); err == nil {
		k.SetStringValue("", "Go-CloudDrive")
		k.Close()
	}
	if iconPath != "" {
		if k, _, err := registry.CreateKey(registry.CURRENT_USER, base+`\DefaultIcon`, registry.SET_VALUE); err == nil {
			k.SetStringValue("", iconPath)
			k.Close()
		}
	}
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
