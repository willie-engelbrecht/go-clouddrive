package syncengine

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"go-clouddrive/internal/client/apiclient"
	"go-clouddrive/internal/client/state"
	"go-clouddrive/internal/shared/gcrypto"
)

// errBusy means the local file is still being written; try again shortly.
var errBusy = errors.New("file is busy")

// stableAfter is how long a file must be left alone before it is uploaded.
const stableAfter = 2 * time.Second

// push makes the server match the local state of o.path.
func (e *Engine) push(o *op) error {
	sp, rel := o.sp, o.path
	if sp.readOnly || sp.skip(rel) {
		return nil
	}
	l, exists, err := sp.stat(rel)
	if err != nil {
		return err
	}
	idx, known := e.st.Get(sp.id, rel)

	switch {
	case !exists && !known:
		return nil

	case !exists: // deleted locally
		if !sp.rootExists() {
			return nil // the whole folder is gone: see ensureRoot
		}
		base := idx.Version
		if idx.IsDir {
			base = 0
		}
		err := e.api.Delete(e.ctx, sp.id, rel, base)
		if apiclient.StatusOf(err) == http.StatusConflict {
			// Changed on the server meanwhile: keep the newer remote copy,
			// the pull brings it back.
			e.st.Delete(sp.id, rel)
			e.requestPull(sp)
			return nil
		}
		if err != nil {
			return err
		}
		e.log.Info("deleted remote", "path", sp.show(rel))
		return e.st.Delete(sp.id, rel)

	case l.isDir:
		if known && idx.IsDir {
			return nil
		}
		if known { // was a file, now a directory
			if err := e.api.Delete(e.ctx, sp.id, rel, 0); err != nil {
				return err
			}
			e.st.Delete(sp.id, rel)
		}
		if err := e.api.Mkdir(e.ctx, sp.id, rel); err != nil {
			return err
		}
		return e.st.Put(sp.id, rel, state.Entry{IsDir: true})

	default: // a file
		if known && l.unchanged(idx) {
			return nil
		}
		if known && idx.IsDir { // was a directory, now a file
			if err := e.api.Delete(e.ctx, sp.id, rel, 0); err != nil {
				return err
			}
			e.st.Delete(sp.id, rel)
			idx, known = state.Entry{}, false
		}
		if time.Since(time.Unix(0, l.mtimeNs)) < stableAfter {
			return errBusy
		}
		return e.upload(sp, rel, l, idx, known)
	}
}

// upload encrypts a local file into the scratch folder and sends it.
func (e *Engine) upload(sp *space, rel string, l localInfo, idx state.Entry, known bool) error {
	start := time.Now()
	src, err := os.Open(sp.abs(rel))
	if err != nil {
		if isSharingViolation(err) {
			return errBusy // another program is still writing it
		}
		return err
	}
	tmp, err := os.CreateTemp(e.tmpDir(sp), "up-*.gocd-part")
	if err != nil {
		src.Close()
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()

	key := sp.keys[sp.kv]
	mac := gcrypto.NewContentMAC(gcrypto.MACKey(key))
	sha := sha256.New()
	sample, err := readSample(src)
	if err != nil {
		src.Close()
		return err
	}
	enc, err := newContentWriter(io.MultiWriter(tmp, sha), key, sample)
	if err != nil {
		src.Close()
		return err
	}
	n, err := io.Copy(io.MultiWriter(enc, mac), sampled(sample, src))
	src.Close()
	if err != nil {
		return err
	}
	if err := enc.Close(); err != nil {
		return err
	}
	// The file must not have changed while it was read.
	after, exists, err := sp.stat(rel)
	if err != nil || !exists || after != l || n != l.size {
		return errBusy
	}
	macHex := hex.EncodeToString(mac.Sum(nil))
	if known && kvOf(idx.KV) == sp.kv && macEqual(macHex, idx.MAC) {
		// Only the timestamp changed.
		idx.Size, idx.MTimeNs = l.size, l.mtimeNs
		return e.st.Put(sp.id, rel, idx)
	}
	cipherSize := enc.size()
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return err
	}
	base := int64(0)
	if known {
		base = idx.Version
	}
	entry, err := e.api.Upload(e.ctx, sp.id, apiclient.UploadInfo{
		Path: rel, BaseVersion: base, PlainSize: n, CipherSize: cipherSize, MTime: l.mtimeNs / 1e6,
		ContentMAC: macHex, CipherSHA256: hex.EncodeToString(sha.Sum(nil)), KeyVersion: sp.kv, Compression: enc.compression,
	}, tmp)
	if apiclient.StatusOf(err) == http.StatusConflict {
		// Someone else changed it first; the pull resolves the conflict.
		e.requestPull(sp)
		return nil
	}
	e.record(sp, true, rel, n, cipherSize, time.Since(start), err)
	if err != nil {
		return err
	}
	e.stats.FilesUp.Add(1)
	e.log.Info("uploaded", "path", sp.show(rel), "bytes", n, "version", entry.Version, "dur", time.Since(start).Round(time.Millisecond))
	return e.st.Put(sp.id, rel, state.Entry{FileID: entry.ID, Version: entry.Version, Size: l.size, MTimeNs: l.mtimeNs, MAC: macHex, KV: sp.kv})
}

func (e *Engine) tmpDir(sp *space) string {
	d := filepath.Join(sp.root, TmpDirName)
	if err := os.MkdirAll(d, 0o700); err == nil {
		hideFile(d)
	}
	return d
}

// record adds a transfer to the history: n bytes of the file, sent as
// sent bytes (compressed and encrypted).
func (e *Engine) record(sp *space, up bool, rel string, n, sent int64, d time.Duration, err error) {
	r := state.Record{Time: time.Now(), Up: up, Path: sp.show(rel), Bytes: n, Sent: sent, Duration: d, OK: err == nil}
	if err != nil {
		r.Err = sp.hide(err).Error()
	}
	e.st.AddHistory(r)
}
