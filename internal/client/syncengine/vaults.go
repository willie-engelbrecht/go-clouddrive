package syncengine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"go-clouddrive/internal/client/state"
)

// A vault syncs like a shared folder while it is unlocked. Locked, it is not
// synced at all: New removes its files from this device, before anything
// watches the folder, so that is never taken as deleting them.

// lockedSuffix names the shortcut that stands in for a locked vault.
const lockedSuffix = " (locked)"

// mountsOf returns the folder of each shared folder and vault, relative to
// the sync folder; it is kept once chosen.
func mountsOf(st *state.DB) map[int64]string {
	m := map[int64]string{}
	json.Unmarshal([]byte(st.GetMeta("mounts")), &m)
	return m
}

func isVaultMount(rel string) bool { return strings.HasPrefix(rel, VaultDirName+"/") }

// MountOf returns the folder of a shared folder or vault relative to the
// sync folder, or "" if it has none yet.
func MountOf(st *state.DB, space int64) string { return mountsOf(st)[space] }

// arrangeVaults empties the folders of locked vaults and keeps a shortcut in
// the place of each.
func (e *Engine) arrangeVaults(personal *space, shared, locked []*space, mounts map[int64]string) {
	ext := e.st.GetMeta("shortcut") // the extension shortcuts have here
	for _, sp := range locked {
		e.clearVault(sp.id, sp.root)
		if e.opts.WriteShortcut == nil {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(sp.root), 0o755); err != nil {
			e.log.Warn("vault shortcut", "err", err)
			continue
		}
		name, err := e.opts.WriteShortcut(sp.root+lockedSuffix, sp.id)
		if errors.Is(err, errors.ErrUnsupported) {
			continue
		}
		if err != nil {
			e.log.Warn("vault shortcut", "err", err)
			continue
		}
		e.shortcuts = append(e.shortcuts, name)
		ext = strings.TrimPrefix(name, sp.root+lockedSuffix)
	}
	e.st.SetMeta("shortcut", ext)
	for _, sp := range shared {
		if sp.vault {
			os.Remove(sp.root + lockedSuffix + ext)
		}
	}
	for _, rel := range mounts {
		if isVaultMount(rel) {
			personal.skipDirs = append(personal.skipDirs, rel+lockedSuffix+ext)
		}
	}
}

// clearVault removes the local copies of a vault that match what was last
// synced. Files with changes the server does not have stay, with their index
// entries, so they upload once the vault is unlocked again.
func (e *Engine) clearVault(id int64, root string) {
	sp := &space{id: id, root: root, vault: true}
	os.RemoveAll(filepath.Join(root, TmpDirName))
	known := e.st.Under(id, "")
	var gone, dirs []string
	filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		rel, _ := sp.rel(p)
		switch {
		case d.IsDir():
			dirs = append(dirs, p)
		case systemFile(d.Name()):
			os.Remove(p) // e.g. thumbnails of the vault's pictures
		default:
			if l, ok, err := sp.stat(rel); err == nil && ok {
				if idx, k := known[rel]; k && l.unchanged(idx) {
					os.Remove(p)
				}
			}
		}
		return nil
	})
	sort.Slice(dirs, func(i, j int) bool { return len(dirs[i]) > len(dirs[j]) })
	for _, d := range dirs {
		os.Remove(d) // only if it is empty now
	}
	for rel := range known {
		if _, err := os.Lstat(sp.abs(rel)); errors.Is(err, fs.ErrNotExist) {
			gone = append(gone, rel)
		}
	}
	if err := e.st.DeletePaths(id, gone); err != nil {
		e.log.Warn("vault index", "err", err)
	}
	// Everything is fetched anew after unlocking.
	e.st.SetCursor(id, 0)
	e.st.SetMeta(rulesKey(id), "")
}

// systemFile reports files the operating system adds by itself.
func systemFile(name string) bool {
	switch strings.ToLower(name) {
	case "desktop.ini", "thumbs.db", ".ds_store":
		return true
	}
	return false
}

// CountFiles counts the files below a folder: what is left of a vault after
// locking it.
func CountFiles(dir string) int {
	n := 0
	filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			n++
		}
		return nil
	})
	return n
}

// Settle uploads what changed in a space and returns once the server has all
// of it, or with ctx's error.
func (e *Engine) Settle(ctx context.Context, id int64) error {
	for _, sp := range e.spaces {
		if sp.id != id || sp.readOnly {
			continue
		}
		for i := 0; !e.settledAll(sp); i++ {
			if i%10 == 0 {
				e.markDirty(sp, "")
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-e.ctx.Done():
				return e.ctx.Err()
			case <-time.After(300 * time.Millisecond):
			}
		}
	}
	return nil
}

// settledAll reports whether the local files of a space match the index.
func (e *Engine) settledAll(sp *space) bool {
	local, err := sp.scan("")
	if err != nil {
		return false
	}
	known := e.st.Under(sp.id, "")
	for rel, l := range local {
		k, ok := known[rel]
		if !ok || k.IsDir != l.isDir || (!l.isDir && !l.unchanged(k)) {
			return false
		}
	}
	for rel := range known {
		if _, ok := local[rel]; !ok && !sp.skip(rel) {
			return false
		}
	}
	return true
}

// show returns a path for the log, the history and the status. These outlive
// the unlocked vault, so they never name the files in one.
func (s *space) show(rel string) string {
	if s.vault && rel != "" {
		return "(file in vault " + s.name + ")"
	}
	return rel
}

// hide returns err, or for a vault a version that names no files.
func (s *space) hide(err error) error {
	if !s.vault || err == nil {
		return err
	}
	var pe *fs.PathError
	var le *os.LinkError
	switch {
	case errors.As(err, &pe):
		return fmt.Errorf("%s: %w", pe.Op, pe.Err)
	case errors.As(err, &le):
		return fmt.Errorf("%s: %w", le.Op, le.Err)
	}
	return errors.New(strings.ReplaceAll(err.Error(), s.root, "(vault)"))
}
