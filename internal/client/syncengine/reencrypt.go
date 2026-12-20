package syncengine

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"go-clouddrive/internal/client/apiclient"
	"go-clouddrive/internal/shared/gcrypto"
	"go-clouddrive/internal/shared/proto"
)

// After a passphrase change with re-encryption a space has a new key
// version. reencryptLoop moves the files still encrypted with an older key
// to the current one: download, decrypt, encrypt with the current key and
// upload, all streamed (the plaintext is never written to disk). Any device
// holding the current key does this; a file changed meanwhile is skipped,
// as its new version already uses the current key.
func (e *Engine) reencryptLoop() {
	for {
		for _, sp := range e.spaces {
			if sp.kv > 1 && !sp.readOnly {
				e.reencryptSpace(sp)
			}
		}
		select {
		case <-e.ctx.Done():
			return
		case <-time.After(time.Minute):
		}
	}
}

func (e *Engine) reencryptSpace(sp *space) {
	defer e.setReencrypting(false)
	after := int64(0)
	for {
		list, err := e.api.OldKeyFiles(e.ctx, sp.id, after)
		if err != nil || len(list) == 0 {
			return
		}
		e.setReencrypting(true)
		for _, en := range list {
			after = en.ID
			e.mu.Lock()
			paused := e.paused
			e.mu.Unlock()
			if paused || e.ctx.Err() != nil {
				return
			}
			if err := e.reencrypt(sp, en); err != nil {
				e.log.Warn("re-encrypt", "path", sp.show(en.Path), "err", sp.hide(err))
			}
		}
	}
}

func (e *Engine) setReencrypting(on bool) {
	e.mu.Lock()
	changed := e.reencrypting != on
	e.reencrypting = on
	e.mu.Unlock()
	if changed {
		e.kickStatus()
	}
}

// reencrypt moves one file to the current key version.
func (e *Engine) reencrypt(sp *space, en proto.FileEntry) error {
	unlock := e.locks.lock(sp.lockKey(en.Path))
	defer unlock()
	oldKey, err := sp.keyFor(en.KeyVersion)
	if err != nil {
		return err
	}
	newKey := sp.keys[sp.kv]
	body, err := e.api.Download(e.ctx, sp.id, en.ID, en.Version)
	if apiclient.StatusOf(err) == http.StatusGone {
		return nil // changed meanwhile
	}
	if err != nil {
		return err
	}
	defer body.Close()
	tmp, err := os.CreateTemp(e.tmpDir(sp), "reenc-*.gocd-part")
	if err != nil {
		return errLocal{err}
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()

	oldSHA, newSHA := sha256.New(), sha256.New()
	oldMAC, newMAC := gcrypto.NewContentMAC(gcrypto.MACKey(oldKey)), gcrypto.NewContentMAC(gcrypto.MACKey(newKey))
	dec, err := gcrypto.NewDecryptReader(io.TeeReader(body, oldSHA), oldKey)
	if err != nil {
		return err
	}
	enc, err := gcrypto.NewEncryptWriter(io.MultiWriter(tmp, newSHA), newKey)
	if err != nil {
		return err
	}
	n, err := io.Copy(io.MultiWriter(enc, oldMAC, newMAC), dec)
	if err != nil {
		return err
	}
	if err := enc.Close(); err != nil {
		return err
	}
	io.Copy(oldSHA, body)
	switch {
	case hex.EncodeToString(oldSHA.Sum(nil)) != en.CipherSHA256:
		return fmt.Errorf("encrypted content hash mismatch")
	case !macEqual(hex.EncodeToString(oldMAC.Sum(nil)), en.ContentMAC) || n != en.Size:
		return fmt.Errorf("decrypted content does not match")
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return err
	}
	macHex := hex.EncodeToString(newMAC.Sum(nil))
	entry, err := e.api.Upload(e.ctx, sp.id, apiclient.UploadInfo{
		Path: en.Path, BaseVersion: en.Version, PlainSize: n, CipherSize: gcrypto.CipherSize(n), MTime: en.MTime,
		ContentMAC: macHex, CipherSHA256: hex.EncodeToString(newSHA.Sum(nil)), KeyVersion: sp.kv, Reencrypt: true,
	}, tmp)
	if apiclient.StatusOf(err) == http.StatusConflict {
		return nil // changed meanwhile
	}
	if err != nil {
		return err
	}
	// The local copy (if synced) holds the same content: keep the index in
	// step so it is not downloaded again.
	if idx, ok := e.st.Get(sp.id, en.Path); ok && idx.Version == en.Version {
		idx.FileID, idx.Version, idx.MAC, idx.KV = entry.ID, entry.Version, macHex, sp.kv
		if err := e.st.Put(sp.id, en.Path, idx); err != nil {
			return err
		}
	}
	e.log.Info("re-encrypted", "path", sp.show(en.Path), "bytes", n, "key_version", sp.kv)
	return nil
}
