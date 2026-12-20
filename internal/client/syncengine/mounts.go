package syncengine

import (
	"encoding/json"
	"errors"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// SharedDirName is the folder in the sync folder where shared folders
// appear, each as SharedDirName/<its name>. Vaults appear in VaultDirName
// while they are unlocked.
const (
	SharedDirName = "Shared"
	VaultDirName  = "Vaults"
)

// mountName turns a space name into a folder name that is valid on every
// system and not taken.
func mountName(name string, id int64, taken func(string) bool) string {
	m := strings.Map(func(r rune) rune {
		if r < 32 || strings.ContainsRune(`<>:"/\|?*`, r) {
			return '_'
		}
		return r
	}, name)
	m = strings.TrimRight(strings.TrimSpace(m), ". ")
	if m == "" {
		m = "Shared folder"
	}
	if taken(m) {
		m += " (" + strconv.FormatInt(id, 10) + ")"
	}
	return m
}

// arrangeSpaces places shared spaces below the personal one and tells the
// personal space which folders to leave alone: the shared folders and the
// top-level folders excluded on this device. listed holds the ids of every
// shared space the user is a member of, also those that cannot sync yet. It
// also tidies up after changes since the last start: the folder of a share
// that is gone moves out of the sync folder, and local copies in a newly
// excluded folder are removed if they have no unsynced changes. So are those
// in a locked vault.
func (e *Engine) arrangeSpaces(root string, personal *space, shared, locked []*space, listed map[int64]bool, excluded []string) {
	abs := func(rel string) string { return filepath.Join(root, filepath.FromSlash(rel)) }
	mounts := mountsOf(e.st)

	for id, rel := range mounts {
		if listed[id] {
			continue
		}
		if isVaultMount(rel) {
			e.clearVault(id, abs(rel)) // what is left has unsynced changes
			os.Remove(abs(rel) + lockedSuffix + e.st.GetMeta("shortcut"))
		}
		if err := moveAside(root, abs(rel)); err != nil {
			// Still skipped below, so it does not upload as personal files.
			e.log.Warn("move folder no longer shared", "folder", rel, "err", err)
			continue
		}
		e.log.Info("folder is no longer shared with you", "folder", rel)
		e.forgetSpace(id)
		delete(mounts, id)
	}
	mounted := slices.Concat(shared, locked)
	sort.Slice(mounted, func(i, j int) bool { return mounted[i].id < mounted[j].id })
	for _, sp := range mounted {
		rel, ok := mounts[sp.id]
		if !ok {
			// Never take over a folder that exists: its files would be
			// uploaded to everyone the new folder is shared with.
			dir := SharedDirName + "/"
			if sp.vault {
				dir = VaultDirName + "/"
			}
			rel = dir + mountName(sp.name, sp.id, func(m string) bool {
				r := dir + m
				for _, other := range mounts {
					if strings.EqualFold(other, r) {
						return true
					}
				}
				_, err := os.Lstat(abs(r))
				return err == nil || len(e.st.Under(personal.id, r)) > 0
			})
			mounts[sp.id] = rel
		}
		sp.root, sp.shared = abs(rel), true
		if sp.keys != nil {
			e.ensureRoot(sp)
		}
	}
	e.arrangeVaults(personal, shared, locked, mounts)
	for _, rel := range mounts {
		personal.skipDirs = append(personal.skipDirs, rel)
	}
	b, _ := json.Marshal(mounts)
	e.st.SetMeta("mounts", string(b))

	for _, x := range excluded {
		x = strings.Trim(path.Clean("/"+filepath.ToSlash(x)), "/")
		if x == "" || strings.EqualFold(x, SharedDirName) || strings.EqualFold(x, VaultDirName) {
			continue
		}
		personal.skipDirs = append(personal.skipDirs, x)
		if len(e.st.Under(personal.id, x)) > 0 {
			e.log.Info("folder excluded from sync on this device", "folder", x)
			e.dropLocal(personal, x)
		}
	}
	sort.Strings(personal.skipDirs)
}

func (s *space) rootExists() bool {
	_, err := os.Stat(s.root)
	return err == nil
}

// ensureRoot reports whether a space can be pulled into its folder. A shared
// folder that was deleted or moved away is made again and fetched anew: that
// is never taken as deleting everything in it for all its members. Only the
// space's puller calls it once the engine runs, as it resets the cursor.
func (e *Engine) ensureRoot(sp *space) bool {
	_, err := os.Stat(sp.root)
	if err == nil {
		return true
	}
	if !sp.shared || !errors.Is(err, os.ErrNotExist) || !(&space{root: filepath.Dir(filepath.Dir(sp.root))}).rootExists() {
		return false
	}
	e.forgetSpace(sp.id)
	if err := os.MkdirAll(sp.root, 0o755); err != nil {
		e.log.Warn("create shared folder", "folder", sp.root, "err", err)
		return false
	}
	return true
}

// moveAside takes a folder out of the sync folder, to a sibling named
// "<sync folder> - no longer shared". Nothing is deleted: the files may
// exist nowhere else.
func moveAside(root, dir string) error {
	if err := os.Remove(dir); err == nil || errors.Is(err, os.ErrNotExist) {
		return nil // empty, or already gone
	}
	to := filepath.Join(filepath.Dir(root), filepath.Base(root)+" - no longer shared")
	if err := os.MkdirAll(to, 0o755); err != nil {
		return err
	}
	dst := filepath.Join(to, filepath.Base(dir))
	for n := 2; ; n++ {
		if _, err := os.Lstat(dst); errors.Is(err, os.ErrNotExist) {
			return os.Rename(dir, dst)
		} else if err != nil {
			return err
		}
		dst = filepath.Join(to, filepath.Base(dir)+" ("+strconv.Itoa(n)+")")
	}
}

// dropLocal forgets the index entries at and below prefix and deletes the
// local copies that match them; a file changed since its last sync is kept.
func (e *Engine) dropLocal(sp *space, prefix string) {
	entries := e.st.Under(sp.id, prefix)
	var dirs []string
	for rel, idx := range entries {
		if idx.IsDir {
			dirs = append(dirs, rel)
			continue
		}
		if l, ok, err := sp.stat(rel); err == nil && ok && l.unchanged(idx) {
			os.Remove(sp.abs(rel))
		}
	}
	// Deepest first, and only folders left empty.
	sort.Slice(dirs, func(i, j int) bool { return len(dirs[i]) > len(dirs[j]) })
	for _, d := range dirs {
		os.Remove(sp.abs(d))
	}
	e.st.Delete(sp.id, prefix)
}

// forgetSpace drops a space's index, cursor and rules, so it syncs anew.
func (e *Engine) forgetSpace(id int64) {
	for rel := range e.st.Under(id, "") {
		e.st.Delete(id, rel)
	}
	e.st.SetCursor(id, 0)
	e.st.SetMeta(rulesKey(id), "")
}
