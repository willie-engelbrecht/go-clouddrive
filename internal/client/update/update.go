// Package update keeps the client up to date. The server names the current
// installer for each OS; a client whose version differs downloads it and, on
// Windows, replaces itself and restarts. On Linux installing needs root, so
// the user is told instead.
package update

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"go-clouddrive/internal/client/apiclient"
	"go-clouddrive/internal/shared/proto"
	"go-clouddrive/internal/shared/version"
)

// Marker is the file (in the config directory) a client writes once it is
// up. Replace waits for it to know the new version works.
const Marker = "update-ok"

// Check returns the update the server offers for this OS, or nil when this
// client is current, a development build, or skip (a version that failed
// to start before).
func Check(ctx context.Context, api *apiclient.Client, skip string) (*proto.ClientUpdate, error) {
	if version.Version == "dev" {
		return nil, nil
	}
	u, err := api.ClientUpdate(ctx, runtime.GOOS)
	if err != nil || u == nil || u.Version == "" || u.Version == version.Version || u.Version == skip {
		return nil, err
	}
	return u, nil
}

// InstalledPath is where the Windows install script puts the client. Only
// a client running from there updates itself.
func InstalledPath() string {
	return filepath.Join(os.Getenv("LOCALAPPDATA"), "Programs", "GoCloudDrive", "gocd.exe")
}

// IsInstalled reports whether exe is the installed Windows client.
func IsInstalled(exe string) bool {
	return runtime.GOOS == "windows" && os.Getenv("LOCALAPPDATA") != "" && strings.EqualFold(filepath.Clean(exe), InstalledPath())
}

// Download saves the installer u at dst, checking its size and SHA-256.
func Download(ctx context.Context, api *apiclient.Client, u *proto.ClientUpdate, dst string) error {
	body, err := api.DownloadInstaller(ctx, u.File)
	if err != nil {
		return err
	}
	defer body.Close()
	tmp := dst + ".part"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(body, u.Size+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && (n != u.Size || hex.EncodeToString(h.Sum(nil)) != u.SHA256) {
		err = fmt.Errorf("download of %s is damaged (%d bytes, want %d, or wrong checksum)", u.File, n, u.Size)
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}

// Replace puts newFile in the place of exe (a running program can be
// renamed on Windows, not overwritten), starts it with args and waits until
// it writes marker. If it does not, the old version is put back and started
// again, and the error says why.
func Replace(exe, newFile string, args []string, marker string, wait time.Duration) error {
	old := exe + ".old"
	os.Remove(old)
	os.Remove(marker)
	if err := os.Rename(exe, old); err != nil {
		return err
	}
	if err := os.Rename(newFile, exe); err != nil {
		os.Rename(old, exe)
		return err
	}
	err := startAndWait(exe, args, marker, wait)
	if err == nil {
		refreshIcon(exe)
		return nil
	}
	// Roll back. The failed program may need a moment to release its file.
	var rerr error
	for range 50 {
		if rerr = os.Remove(exe); rerr == nil || errors.Is(rerr, os.ErrNotExist) {
			rerr = os.Rename(old, exe)
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if rerr != nil {
		return fmt.Errorf("%w; putting the old version back failed: %v", err, rerr)
	}
	if serr := exec.Command(exe, args...).Start(); serr != nil {
		return fmt.Errorf("%w; restarting the old version failed: %v", err, serr)
	}
	return err
}

func startAndWait(exe string, args []string, marker string, wait time.Duration) error {
	cmd := exec.Command(exe, args...)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("new version does not start: %w", err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	deadline := time.After(wait)
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		if _, err := os.Stat(marker); err == nil {
			return nil // it runs; leave it running
		}
		select {
		case err := <-exited:
			if _, serr := os.Stat(marker); serr == nil {
				return nil // it was up before it exited
			}
			return fmt.Errorf("new version stopped right after starting (%v)", err)
		case <-deadline:
			cmd.Process.Kill()
			<-exited
			return errors.New("new version did not start in time")
		case <-tick.C:
		}
	}
}

// Cleanup removes the previous version an update left next to exe. That
// program may still be exiting, so it retries for a while.
func Cleanup(exe string) {
	old := exe + ".old"
	for range 30 {
		if err := os.Remove(old); err == nil || errors.Is(err, os.ErrNotExist) {
			return
		}
		time.Sleep(2 * time.Second)
	}
}
