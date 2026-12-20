package syncengine

import (
	"crypto/hmac"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"go-clouddrive/internal/client/state"
	"go-clouddrive/internal/shared/gcrypto"
	"go-clouddrive/internal/shared/proto"
)

// TmpDirName is the engine's scratch folder inside the sync root; it is on
// the same volume, so finished downloads can be renamed into place.
const TmpDirName = ".gocd-tmp"

// space is a synced space and the local folder it maps to.
type space struct {
	id       int64
	name     string
	root     string           // absolute local folder
	keys     map[int64][]byte // space key by version
	kv       int64            // the version new uploads use
	readOnly bool
	trigger  chan struct{} // ask the puller to fetch changes
	rewind   atomic.Bool   // the puller must start over from the first change
	skipDirs []string      // folders not synced in this space
	shared   bool          // a shared folder or vault inside the sync folder
	vault    bool
	rules    atomic.Pointer[rules]
}

func (s *space) abs(rel string) string {
	if rel == "" {
		return s.root
	}
	return filepath.Join(s.root, filepath.FromSlash(rel))
}

// rel converts an absolute local path to the space's relative path.
func (s *space) rel(abs string) (string, bool) {
	r, err := filepath.Rel(s.root, abs)
	if err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
		return "", false
	}
	if r == "." {
		return "", true
	}
	return filepath.ToSlash(r), true
}

func (s *space) lockKey(rel string) string { return fmt.Sprintf("%d|%s", s.id, rel) }

// ignored reports paths that are never synced: our scratch folder, OS
// metadata files and editor lock/temp files.
func ignored(rel string) bool {
	for _, part := range strings.Split(rel, "/") {
		lp := strings.ToLower(part)
		switch {
		case part == TmpDirName, lp == "desktop.ini", lp == "thumbs.db", lp == ".ds_store",
			strings.HasPrefix(part, "~$"), strings.HasPrefix(part, ".~lock."),
			strings.HasSuffix(lp, ".gocd-part"), strings.HasSuffix(lp, ".tmp"):
			return true
		}
	}
	return false
}

// localInfo is what a scan learns about a local path.
type localInfo struct {
	isDir   bool
	size    int64
	mtimeNs int64
}

func infoOf(fi fs.FileInfo) localInfo {
	return localInfo{isDir: fi.IsDir(), size: fi.Size(), mtimeNs: fi.ModTime().UnixNano()}
}

// unchanged reports whether a local file still matches its index entry.
func (l localInfo) unchanged(e state.Entry) bool {
	return !l.isDir && !e.IsDir && l.size == e.Size && l.mtimeNs == e.MTimeNs
}

// stat returns information about a local path; ok is false if it does not
// exist or is not a regular file or directory (symlinks are not synced).
func (s *space) stat(rel string) (localInfo, bool, error) {
	fi, err := os.Lstat(s.abs(rel))
	if errors.Is(err, fs.ErrNotExist) {
		return localInfo{}, false, nil
	}
	if err != nil {
		return localInfo{}, false, err
	}
	if !fi.IsDir() && !isFile(fi.Mode()) {
		return localInfo{}, false, nil
	}
	return infoOf(fi), true, nil
}

// scan returns the local paths at and below rel.
func (s *space) scan(rel string) (map[string]localInfo, error) {
	out := map[string]localInfo{}
	start := s.abs(rel)
	fi, err := os.Lstat(start)
	if errors.Is(err, fs.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	if !fi.IsDir() {
		if isFile(fi.Mode()) && rel != "" {
			out[rel] = infoOf(fi)
		}
		return out, nil
	}
	err = filepath.WalkDir(start, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == start {
				return err
			}
			return nil // vanished or unreadable: the next scan will see it
		}
		r, ok := s.rel(p)
		if !ok || r == "" {
			return nil
		}
		if s.skip(r) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 || (!d.IsDir() && !isFile(d.Type())) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		out[r] = infoOf(info)
		return nil
	})
	return out, err
}

var errNoKey = errors.New("this device does not have the file's encryption key; unlock it with the current passphrase")

// keyFor returns the space key of a version (0 means 1).
func (s *space) keyFor(v int64) ([]byte, error) {
	if k := s.keys[kvOf(v)]; k != nil {
		return k, nil
	}
	return nil, errNoKey
}

func kvOf(v int64) int64 { return max(v, 1) }

// hashFile returns the content MAC of a local file under key version kv.
func (s *space) hashFile(rel string, kv int64) (string, error) {
	key, err := s.keyFor(kv)
	if err != nil {
		return "", err
	}
	f, err := os.Open(s.abs(rel))
	if err != nil {
		return "", err
	}
	defer f.Close()
	m := gcrypto.NewContentMAC(gcrypto.MACKey(key))
	if _, err := io.Copy(m, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(m.Sum(nil)), nil
}

func macEqual(a, b string) bool { return hmac.Equal([]byte(a), []byte(b)) }

// conflictName returns a free name for a conflicting local copy, e.g.
// "report (conflict laptop 2026-12-18 1504).docx".
func (s *space) conflictName(rel, device string) string {
	dir, base := path.Split(rel)
	ext := path.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	stamp := time.Now().Format("2006-01-02 1504")
	for i := 1; ; i++ {
		suffix := ""
		if i > 1 {
			suffix = fmt.Sprintf(" %d", i)
		}
		name := fmt.Sprintf("%s%s (conflict %s %s%s)%s", dir, stem, device, stamp, suffix, ext)
		if _, err := os.Lstat(s.abs(name)); errors.Is(err, fs.ErrNotExist) {
			return name
		}
	}
}

// topmost keeps only the paths that have no ancestor in the set.
func topmost(paths map[string]bool) []string {
	var out []string
	for p := range paths {
		top := true
		for a := proto.Parent(p); a != ""; a = proto.Parent(a) {
			if paths[a] {
				top = false
				break
			}
		}
		if top {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

// reconcile compares the local tree below roots with the index and queues
// the work to make the server match. Renames are detected and sent as
// server-side moves instead of upload + delete.
func (e *Engine) reconcile(sp *space, roots []string) {
	if !sp.rootExists() {
		// It would look like every file being deleted.
		e.log.Warn("folder is missing", "folder", sp.root)
		e.requestPull(sp)
		return
	}
	if sp.readOnly {
		return
	}
	local := map[string]localInfo{}
	known := map[string]state.Entry{}
	for _, r := range roots {
		l, err := sp.scan(r)
		if err != nil {
			e.log.Warn("scan", "path", sp.show(r), "err", sp.hide(err))
			return // never treat an unreadable tree as deleted
		}
		for k, v := range l {
			local[k] = v
		}
		for k, v := range e.st.Under(sp.id, r) {
			if !sp.skip(k) {
				known[k] = v
			}
		}
	}

	missing := map[string]bool{} // in index, gone locally (or type changed)
	added := map[string]bool{}   // local, not in index (or type changed)
	var changed []string
	for p, k := range known {
		if l, ok := local[p]; !ok || l.isDir != k.IsDir {
			missing[p] = true
		}
	}
	for p, l := range local {
		k, ok := known[p]
		switch {
		case !ok || k.IsDir != l.isDir:
			added[p] = true
		case !l.isDir && !l.unchanged(k):
			changed = append(changed, p)
		}
	}

	e.detectDirMoves(sp, local, known, missing, added)
	e.detectFileMoves(sp, local, known, missing, added)

	for p := range added {
		e.q.add(&op{kind: opPush, sp: sp, path: p, size: local[p].size})
	}
	for _, p := range changed {
		e.q.add(&op{kind: opPush, sp: sp, path: p, size: local[p].size})
	}
	for _, p := range topmost(missing) {
		if added[p] {
			continue // type change: the push of p handles both sides
		}
		e.q.add(&op{kind: opPush, sp: sp, path: p})
	}
}

// detectDirMoves finds missing directories whose complete file set (names,
// sizes and modification times) reappeared under a new directory.
func (e *Engine) detectDirMoves(sp *space, local map[string]localInfo, known map[string]state.Entry, missing, added map[string]bool) {
	var gone, fresh []string
	for _, p := range topmost(missing) {
		if known[p].IsDir {
			gone = append(gone, p)
		}
	}
	for _, p := range topmost(added) {
		if local[p].isDir {
			fresh = append(fresh, p)
		}
	}
	for _, from := range gone {
		var files []string
		for p, k := range known {
			if !k.IsDir && strings.HasPrefix(p, from+"/") {
				files = append(files, strings.TrimPrefix(p, from))
			}
		}
		if len(files) == 0 {
			continue // an empty dir: plain delete + mkdir is as cheap
		}
		for i, to := range fresh {
			if to == "" || !e.sameTree(local, known, from, to, files) {
				continue
			}
			if err := e.moveRemote(sp, from, to, 0, local); err != nil {
				e.log.Warn("move dir", "from", sp.show(from), "to", sp.show(to), "err", sp.hide(err))
				break
			}
			for p := range missing {
				if proto.IsUnder(p, from) {
					delete(missing, p)
				}
			}
			for p := range added {
				if proto.IsUnder(p, to) {
					delete(added, p)
				}
			}
			fresh[i] = ""
			break
		}
	}
}

func (e *Engine) sameTree(local map[string]localInfo, known map[string]state.Entry, from, to string, files []string) bool {
	n := 0
	for p, l := range local {
		if !l.isDir && strings.HasPrefix(p, to+"/") {
			n++
		}
	}
	if n != len(files) {
		return false
	}
	for _, suffix := range files {
		l, ok := local[to+suffix]
		if !ok || !l.unchanged(known[from+suffix]) {
			return false
		}
	}
	return true
}

// detectFileMoves pairs missing files with new files of the same size and
// modification time, confirmed by content MAC.
func (e *Engine) detectFileMoves(sp *space, local map[string]localInfo, known map[string]state.Entry, missing, added map[string]bool) {
	bySig := map[[2]int64][]string{}
	for p := range missing {
		if k := known[p]; !k.IsDir {
			sig := [2]int64{k.Size, k.MTimeNs}
			bySig[sig] = append(bySig[sig], p)
		}
	}
	if len(bySig) == 0 {
		return
	}
	news := make([]string, 0, len(added))
	for p := range added {
		news = append(news, p)
	}
	sort.Strings(news)
	for _, to := range news {
		l := local[to]
		if l.isDir {
			continue
		}
		sig := [2]int64{l.size, l.mtimeNs}
		cands := bySig[sig]
		if len(cands) == 0 {
			continue
		}
		macs := map[int64]string{} // by key version; "" if unreadable
		for i, from := range cands {
			k := known[from]
			mac, ok := macs[kvOf(k.KV)]
			if !ok {
				mac, _ = sp.hashFile(to, k.KV)
				macs[kvOf(k.KV)] = mac
			}
			if mac == "" || !macEqual(k.MAC, mac) {
				continue
			}
			if err := e.moveRemote(sp, from, to, k.Version, local); err != nil {
				e.log.Warn("move file", "from", sp.show(from), "to", sp.show(to), "err", sp.hide(err))
				break
			}
			delete(missing, from)
			delete(added, to)
			bySig[sig] = append(cands[:i:i], cands[i+1:]...)
			break
		}
	}
}

// moveRemote renames from to to on the server and moves the index entries.
func (e *Engine) moveRemote(sp *space, from, to string, baseVersion int64, local map[string]localInfo) error {
	unlock := e.locks.lock(sp.lockKey(from), sp.lockKey(to))
	defer unlock()
	resp, err := e.api.Move(e.ctx, sp.id, from, to, baseVersion)
	if err != nil {
		return err
	}
	old := e.st.Under(sp.id, from)
	e.st.Delete(sp.id, from)
	for _, en := range resp.Entries {
		suffix := strings.TrimPrefix(en.Path, to)
		prev := old[from+suffix]
		l := local[en.Path]
		e.st.Put(sp.id, en.Path, state.Entry{FileID: en.ID, Version: en.Version, IsDir: en.IsDir,
			Size: l.size, MTimeNs: l.mtimeNs, MAC: prev.MAC, KV: prev.KV})
	}
	e.log.Info("moved", "from", sp.show(from), "to", sp.show(to))
	return nil
}
