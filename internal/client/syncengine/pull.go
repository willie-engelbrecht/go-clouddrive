package syncengine

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"time"

	"go-clouddrive/internal/client/apiclient"
	"go-clouddrive/internal/client/state"
	"go-clouddrive/internal/shared/gcrypto"
	"go-clouddrive/internal/shared/proto"
)

// errLocal marks a problem with the local file system that retrying will
// not fix soon (for example a name Windows does not allow). The change is
// skipped instead of blocking the change cursor.
type errLocal struct{ error }

// errLocalRoot stops pulling into a folder that is missing.
var errLocalRoot = errors.New("the local folder is missing")

// pull makes the local path match a server entry.
func (e *Engine) pull(o *op) error {
	sp, en := o.sp, o.entry
	rel := en.Path
	if sp.skip(rel) {
		return nil
	}
	if !sp.rootExists() {
		e.requestPull(sp)
		return errLocalRoot
	}
	idx, known := e.st.Get(sp.id, rel)
	if known && idx.Version >= en.Version {
		return nil // we already have this (or a newer) version, e.g. our own upload
	}
	l, exists, err := sp.stat(rel)
	if err != nil {
		return err
	}

	switch {
	case en.Deleted:
		if !known {
			return nil // never synced here: a new local file, the push handles it
		}
		if !exists {
			return e.st.Delete(sp.id, rel)
		}
		if l.isDir {
			e.removeTree(sp, rel)
			return nil
		}
		if l.unchanged(idx) {
			if err := os.Remove(sp.abs(rel)); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			e.log.Info("deleted local", "path", sp.show(rel))
			return e.st.Delete(sp.id, rel)
		}
		// Edited here but deleted elsewhere: the edit wins and is uploaded
		// again as a new file.
		e.st.Delete(sp.id, rel)
		e.q.add(&op{kind: opPush, sp: sp, path: rel, size: l.size})
		return nil

	case en.IsDir:
		if exists && !l.isDir {
			if err := e.keepConflict(sp, rel); err != nil {
				return err
			}
		}
		if err := os.MkdirAll(sp.abs(rel), 0o755); err != nil {
			return errLocal{err}
		}
		return e.st.Put(sp.id, rel, state.Entry{FileID: en.ID, Version: en.Version, IsDir: true})
	}

	// A file.
	if exists && l.isDir {
		if !e.dirEmpty(sp, rel) {
			return errLocal{fmt.Errorf("a local folder is in the way of file %s", sp.show(rel))}
		}
		os.Remove(sp.abs(rel))
		exists = false
	}
	if exists {
		unchanged := known && l.unchanged(idx)
		if unchanged && kvOf(idx.KV) == kvOf(en.KeyVersion) {
			if macEqual(idx.MAC, en.ContentMAC) {
				// Same content (e.g. a move or our own echo): no download.
				idx.FileID, idx.Version = en.ID, en.Version
				return e.st.Put(sp.id, rel, idx)
			}
		} else {
			// Local file unknown to the index, edited here, or indexed
			// under another key version (the file was re-encrypted).
			mac, err := sp.hashFile(rel, en.KeyVersion)
			if err != nil {
				if isSharingViolation(err) {
					return errBusy
				}
				return err
			}
			if macEqual(mac, en.ContentMAC) {
				return e.st.Put(sp.id, rel, state.Entry{FileID: en.ID, Version: en.Version, Size: l.size, MTimeNs: l.mtimeNs,
					MAC: mac, KV: kvOf(en.KeyVersion)})
			}
			if !unchanged {
				if err := e.keepConflict(sp, rel); err != nil {
					return err
				}
			}
		}
	}
	return e.download(sp, en)
}

// keepConflict renames a local file out of the way so a remote version can
// take its name. The renamed copy is uploaded like any new file.
func (e *Engine) keepConflict(sp *space, rel string) error {
	name := sp.conflictName(rel, e.device)
	if err := os.Rename(sp.abs(rel), sp.abs(name)); err != nil {
		if isSharingViolation(err) {
			return errBusy
		}
		return err
	}
	e.st.Delete(sp.id, rel)
	e.log.Warn("conflict: kept local copy", "path", sp.show(rel), "copy", sp.show(name))
	e.q.add(&op{kind: opPush, sp: sp, path: name})
	return nil
}

// download fetches, verifies and decrypts a file into place.
func (e *Engine) download(sp *space, en proto.FileEntry) error {
	start := time.Now()
	rel := en.Path
	key, err := sp.keyFor(en.KeyVersion)
	if err != nil {
		return err
	}
	body, err := e.api.Download(e.ctx, sp.id, en.ID, en.Version)
	if apiclient.StatusOf(err) == http.StatusGone {
		return nil // replaced meanwhile; the newer change arrives separately
	}
	if err != nil {
		return err
	}
	defer body.Close()

	tmp, err := os.CreateTemp(e.tmpDir(sp), "down-*.gocd-part")
	if err != nil {
		return errLocal{err}
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	sha := sha256.New()
	dec, err := gcrypto.NewDecryptReader(io.TeeReader(body, sha), key)
	if err != nil {
		tmp.Close()
		return fmt.Errorf("decrypt %s: %w", sp.show(rel), err)
	}
	mac := gcrypto.NewContentMAC(gcrypto.MACKey(key))
	n, err := io.Copy(io.MultiWriter(tmp, mac), dec)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		io.Copy(sha, body) // hash anything the decrypter did not need
		switch {
		case hex.EncodeToString(sha.Sum(nil)) != en.CipherSHA256:
			err = fmt.Errorf("%s: encrypted content hash mismatch", sp.show(rel))
		case !macEqual(hex.EncodeToString(mac.Sum(nil)), en.ContentMAC) || n != en.Size:
			err = fmt.Errorf("%s: decrypted content does not match", sp.show(rel))
		}
	}
	if err != nil {
		e.record(sp, false, rel, n, en.CipherSize, time.Since(start), err)
		return err
	}

	mt := time.UnixMilli(en.MTime)
	os.Chtimes(tmpName, mt, mt)
	dst := sp.abs(rel)
	// Re-check: if the local file changed during the download, keep it.
	idx, known := e.st.Get(sp.id, rel)
	if l, exists, _ := sp.stat(rel); exists && !(known && l.unchanged(idx)) {
		if err := e.keepConflict(sp, rel); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return errLocal{err}
	}
	if err := replaceFile(tmpName, dst); err != nil {
		if isSharingViolation(err) {
			return errBusy
		}
		return errLocal{err}
	}
	l, _, err := sp.stat(rel)
	if err != nil {
		return err
	}
	e.record(sp, false, rel, n, en.CipherSize, time.Since(start), nil)
	e.stats.FilesDown.Add(1)
	e.log.Info("downloaded", "path", sp.show(rel), "bytes", n, "version", en.Version, "dur", time.Since(start).Round(time.Millisecond))
	return e.st.Put(sp.id, rel, state.Entry{FileID: en.ID, Version: en.Version, Size: l.size, MTimeNs: l.mtimeNs,
		MAC: en.ContentMAC, KV: kvOf(en.KeyVersion)})
}

// replaceFile renames src over dst, retrying briefly: on Windows a virus
// scanner or indexer may hold dst open for a moment.
func replaceFile(src, dst string) error {
	var err error
	for i := 0; i < 5; i++ {
		if err = os.Rename(src, dst); err == nil {
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	return err
}

// removeTree deletes a directory removed on the server, but only the files
// that are unchanged since they were synced. Anything else stays and is
// uploaded again.
func (e *Engine) removeTree(sp *space, rel string) {
	known := e.st.Under(sp.id, rel)
	local, err := sp.scan(rel)
	if err != nil {
		return
	}
	paths := make([]string, 0, len(local))
	for p := range local {
		paths = append(paths, p)
	}
	// Deepest first, so directories are empty when we reach them.
	sort.Slice(paths, func(i, j int) bool { return len(paths[i]) > len(paths[j]) })
	for _, p := range paths {
		l := local[p]
		k, ok := known[p]
		switch {
		case l.isDir:
			if os.Remove(sp.abs(p)) == nil {
				e.st.Delete(sp.id, p)
			}
		case ok && l.unchanged(k):
			if os.Remove(sp.abs(p)) == nil {
				e.st.Delete(sp.id, p)
			}
		default:
			e.st.Delete(sp.id, p)
			e.q.add(&op{kind: opPush, sp: sp, path: p, size: l.size})
		}
	}
	if os.Remove(sp.abs(rel)) == nil {
		e.st.Delete(sp.id, rel)
		e.log.Info("deleted local folder", "path", sp.show(rel))
	}
}

func (e *Engine) dirEmpty(sp *space, rel string) bool {
	entries, err := os.ReadDir(sp.abs(rel))
	return err == nil && len(entries) == 0
}
