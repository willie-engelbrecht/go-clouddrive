package db

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"go-clouddrive/internal/shared/proto"
)

// ---- spaces and keys ----

// ListSpaces returns the spaces userID is a member of.
func (s *Store) ListSpaces(ctx context.Context, userID int64) ([]proto.Space, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT sp.id, sp.name, sp.kind, m.role, sp.change_seq, sp.vault, u.read_only
		FROM space_members m JOIN spaces sp ON sp.id=m.space_id JOIN users u ON u.id=m.user_id
		WHERE m.user_id=? ORDER BY sp.kind, sp.id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []proto.Space{}
	for rows.Next() {
		var sp proto.Space
		var userRO bool
		if err := rows.Scan(&sp.ID, &sp.Name, &sp.Kind, &sp.Role, &sp.Seq, &sp.Vault, &userRO); err != nil {
			return nil, err
		}
		sp.ReadOnly = userRO || sp.Role == "viewer"
		out = append(out, sp)
	}
	return out, rows.Err()
}

// SpaceAccess describes what a user may do in a space. It is the single
// authorization check for all file operations.
type SpaceAccess struct {
	Role       string
	CanWrite   bool
	OwnerID    int64
	OwnerQuota int64
}

func (s *Store) Access(ctx context.Context, userID, spaceID int64) (*SpaceAccess, error) {
	var a SpaceAccess
	var userRO bool
	err := s.DB.QueryRowContext(ctx, `SELECT m.role, u.read_only, sp.owner_user_id, o.quota_bytes
		FROM space_members m JOIN users u ON u.id=m.user_id JOIN spaces sp ON sp.id=m.space_id JOIN users o ON o.id=sp.owner_user_id
		WHERE m.user_id=? AND m.space_id=?`, userID, spaceID).Scan(&a.Role, &userRO, &a.OwnerID, &a.OwnerQuota)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	a.CanWrite = !userRO && (a.Role == "owner" || a.Role == "editor")
	return &a, nil
}

// UsedBytes returns the plaintext bytes stored in spaces owned by userID.
func (s *Store) UsedBytes(ctx context.Context, userID int64) (int64, error) {
	var n int64
	err := s.DB.QueryRowContext(ctx, `SELECT COALESCE(SUM(f.size),0) FROM files f JOIN spaces sp ON sp.id=f.space_id
		WHERE sp.owner_user_id=? AND f.deleted=0`, userID).Scan(&n)
	return n, err
}

// GetKeys returns a user's wrapped keys: the master key and, for each space
// they are a member of, every space key version they hold.
func (s *Store) GetKeys(ctx context.Context, userID int64) (*proto.Keys, error) {
	k := &proto.Keys{SpaceKeys: map[int64][]byte{}, SpaceKeyVersions: map[int64]map[int64][]byte{},
		SealedSpaceKeys: map[int64]map[int64][]byte{}, CurrentVersions: map[int64]int64{}, OldFiles: map[int64]int64{},
		VaultRecovery: map[int64][]byte{}}
	if err := s.DB.QueryRowContext(ctx, `SELECT key_salt, wrapped_master_key, key_epoch, key_change_requested,
		recovery_salt, recovery_wrapped_master_key, public_key, wrapped_private_key, recovery_public_key FROM users WHERE id=?`, userID).
		Scan(&k.Salt, &k.WrappedMasterKey, &k.Epoch, &k.ChangeRequested, &k.RecoverySalt, &k.RecoveryWrappedMasterKey,
			&k.PublicKey, &k.WrappedPrivateKey, &k.RecoveryPublicKey); err != nil {
		return nil, err
	}
	err := s.eachRow(ctx, func(sid, cur, old int64) {
		k.CurrentVersions[sid] = cur
		if old > 0 {
			k.OldFiles[sid] = old
		}
	}, `SELECT m.space_id, sp.key_version, (SELECT COUNT(*) FROM files f WHERE f.space_id=sp.id AND f.deleted=0 AND f.is_dir=0
		AND f.key_version<sp.key_version) FROM space_members m JOIN spaces sp ON sp.id=m.space_id WHERE m.user_id=?`, userID)
	if err != nil {
		return nil, err
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT space_id, version, wrapped_key, sealed FROM space_keys WHERE user_id=?`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var sid, v int64
		var key []byte
		var sealed bool
		if err := rows.Scan(&sid, &v, &key, &sealed); err != nil {
			return nil, err
		}
		if sealed {
			if k.SealedSpaceKeys[sid] == nil {
				k.SealedSpaceKeys[sid] = map[int64][]byte{}
			}
			k.SealedSpaceKeys[sid][v] = key
			continue
		}
		if k.SpaceKeyVersions[sid] == nil {
			k.SpaceKeyVersions[sid] = map[int64][]byte{}
		}
		k.SpaceKeyVersions[sid][v] = key
		if v == k.CurrentVersions[sid] {
			k.SpaceKeys[sid] = key // what clients from before key versions read
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rec, err := s.DB.QueryContext(ctx, `SELECT space_id, vault_recovery FROM space_members WHERE user_id=? AND vault_recovery IS NOT NULL`, userID)
	if err != nil {
		return nil, err
	}
	defer rec.Close()
	for rec.Next() {
		var sid int64
		var key []byte
		if err := rec.Scan(&sid, &key); err != nil {
			return nil, err
		}
		k.VaultRecovery[sid] = key
	}
	return k, rec.Err()
}

// eachRow runs a query returning three integer columns.
func (s *Store) eachRow(ctx context.Context, fn func(a, b, c int64), query string, args ...any) error {
	rows, err := s.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var a, b, c int64
		if err := rows.Scan(&a, &b, &c); err != nil {
			return err
		}
		fn(a, b, c)
	}
	return rows.Err()
}

// SetKeys stores key material uploaded by a client. The master key can only
// be set once (ErrConflict otherwise, so one device can never replace the key
// others use; ChangeKeys does that); space keys are only filled in where the
// user has none, at the space's current version.
func (s *Store) SetKeys(ctx context.Context, userID int64, k *proto.Keys) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		var cur []byte
		if err := tx.QueryRowContext(ctx, `SELECT wrapped_master_key FROM users WHERE id=? FOR UPDATE`, userID).Scan(&cur); err != nil {
			return err
		}
		if len(k.WrappedMasterKey) > 0 {
			if cur != nil && string(cur) != string(k.WrappedMasterKey) {
				return ErrConflict
			}
			if cur == nil {
				if len(k.Salt) == 0 {
					return errors.New("salt required")
				}
				if _, err := tx.ExecContext(ctx, `UPDATE users SET key_salt=?, wrapped_master_key=? WHERE id=?`,
					k.Salt, k.WrappedMasterKey, userID); err != nil {
					return err
				}
			}
		} else if cur == nil {
			return errors.New("master key required")
		}
		if len(k.RecoverySalt) > 0 && len(k.RecoveryWrappedMasterKey) > 0 {
			if _, err := tx.ExecContext(ctx, `UPDATE users SET recovery_salt=?, recovery_wrapped_master_key=?, recovery_public_key=? WHERE id=?`,
				k.RecoverySalt, k.RecoveryWrappedMasterKey, nilIfEmpty(k.RecoveryPublicKey), userID); err != nil {
				return err
			}
		}
		if len(k.PublicKey) > 0 && len(k.WrappedPrivateKey) > 0 {
			// Set once: others may already have sealed keys to it.
			if _, err := tx.ExecContext(ctx, `UPDATE users SET public_key=?, wrapped_private_key=? WHERE id=? AND public_key IS NULL`,
				k.PublicKey, k.WrappedPrivateKey, userID); err != nil {
				return err
			}
		}
		for sid, key := range k.SpaceKeys {
			if _, err := tx.ExecContext(ctx, `INSERT INTO space_keys(space_id, user_id, version, wrapped_key)
				SELECT m.space_id, m.user_id, sp.key_version, ? FROM space_members m JOIN spaces sp ON sp.id=m.space_id
				WHERE m.space_id=? AND m.user_id=? AND NOT EXISTS (SELECT 1 FROM space_keys x WHERE x.space_id=m.space_id AND x.user_id=m.user_id)`,
				key, sid, userID); err != nil {
				return err
			}
		}
		return nil
	})
}

// ErrBadKeyChange rejects a key change that would lose a key still in use.
var ErrBadKeyChange = errors.New("key change must keep every key version in use")

// ChangeKeys replaces a user's passphrase-wrapped master key and rewrapped
// space keys in one step. It fails with ErrConflict when another change
// happened since kc.Epoch. Each space must keep every key version live files
// and kept versions use; its owner may start version current+1 to re-encrypt it. Versions no
// file uses any more are dropped. Keys of vaults stay as they are: they are
// sealed to the public key, which does not change.
func (s *Store) ChangeKeys(ctx context.Context, userID int64, kc *proto.KeyChange) error {
	if len(kc.Salt) == 0 || len(kc.WrappedMasterKey) == 0 {
		return ErrBadKeyChange
	}
	return s.inTx(ctx, func(tx *sql.Tx) error {
		var epoch int64
		var master []byte
		var hasPair bool
		if err := tx.QueryRowContext(ctx, `SELECT key_epoch, wrapped_master_key, public_key IS NOT NULL FROM users WHERE id=? FOR UPDATE`, userID).
			Scan(&epoch, &master, &hasPair); err != nil {
			return err
		}
		if master == nil || epoch != kc.Epoch {
			return ErrConflict
		}
		if hasPair && len(kc.WrappedPrivateKey) == 0 {
			return ErrBadKeyChange // the private key would be lost
		}
		type member struct {
			sid, cur int64
			owner    bool
		}
		var spaces []member
		rows, err := tx.QueryContext(ctx, `SELECT m.space_id, sp.key_version, m.role='owner' FROM space_members m
			JOIN spaces sp ON sp.id=m.space_id WHERE m.user_id=? AND sp.vault=0 ORDER BY sp.id FOR UPDATE`, userID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var m member
			if err := rows.Scan(&m.sid, &m.cur, &m.owner); err != nil {
				rows.Close()
				return err
			}
			spaces = append(spaces, m)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, m := range spaces {
			next := kc.CurrentVersions[m.sid]
			if next == 0 {
				next = m.cur
			}
			if next != m.cur && (next != m.cur+1 || !m.owner) {
				return ErrBadKeyChange
			}
			keys := kc.SpaceKeys[m.sid]
			need := map[int64]bool{next: true}
			used, err := tx.QueryContext(ctx, `SELECT DISTINCT key_version FROM files WHERE space_id=? AND deleted=0 AND is_dir=0
				UNION SELECT DISTINCT key_version FROM file_versions WHERE space_id=?`, m.sid, m.sid)
			if err != nil {
				return err
			}
			for used.Next() {
				var v int64
				if err := used.Scan(&v); err != nil {
					used.Close()
					return err
				}
				need[v] = true
			}
			used.Close()
			if err := used.Err(); err != nil {
				return err
			}
			for v := range need {
				if len(keys[v]) == 0 {
					return ErrBadKeyChange
				}
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM space_keys WHERE space_id=? AND user_id=?`, m.sid, userID); err != nil {
				return err
			}
			for v := range need {
				if _, err := tx.ExecContext(ctx, `INSERT INTO space_keys(space_id, user_id, version, wrapped_key) VALUES (?,?,?,?)`,
					m.sid, userID, v, keys[v]); err != nil {
					return err
				}
			}
			if next != m.cur {
				if _, err := tx.ExecContext(ctx, `UPDATE spaces SET key_version=? WHERE id=?`, next, m.sid); err != nil {
					return err
				}
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE users SET wrapped_private_key=? WHERE id=? AND public_key IS NOT NULL`,
			kc.WrappedPrivateKey, userID); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE users SET key_salt=?, wrapped_master_key=?, key_epoch=key_epoch+1,
			key_change_requested='', recovery_salt=?, recovery_wrapped_master_key=?, recovery_public_key=? WHERE id=?`,
			kc.Salt, kc.WrappedMasterKey, nilIfEmpty(kc.RecoverySalt), nilIfEmpty(kc.RecoveryWrappedMasterKey), nilIfEmpty(kc.RecoveryPublicKey), userID)
		return err
	})
}

func nilIfEmpty(b []byte) any {
	if len(b) == 0 {
		return nil
	}
	return b
}

// UncheckedFiles lists live files of a space uploaded before compression,
// for a client to convert, by id after afterID.
func (s *Store) UncheckedFiles(ctx context.Context, spaceID, afterID int64, limit int) ([]proto.FileEntry, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+fileCols+` FROM files WHERE space_id=? AND deleted=0 AND is_dir=0
		AND compression=? AND id>? ORDER BY id LIMIT ?`, spaceID, CompressionUnchecked, afterID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []proto.FileEntry{}
	for rows.Next() {
		f, err := scanFile(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f.FileEntry)
	}
	return out, rows.Err()
}

// OldKeyFiles lists live files of a space encrypted with an older key
// version than the current one, by id after afterID.
func (s *Store) OldKeyFiles(ctx context.Context, spaceID, afterID int64, limit int) ([]proto.FileEntry, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+fileCols+` FROM files WHERE space_id=? AND deleted=0 AND is_dir=0
		AND key_version<(SELECT key_version FROM spaces WHERE id=?) AND id>? ORDER BY id LIMIT ?`, spaceID, spaceID, afterID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []proto.FileEntry{}
	for rows.Next() {
		f, err := scanFile(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f.FileEntry)
	}
	return out, rows.Err()
}

// PruneSpaceKeys drops old space key versions that no live file or kept
// version uses. It
// returns how many keys it removed.
func (s *Store) PruneSpaceKeys(ctx context.Context) (int64, error) {
	var sids []int64
	err := s.eachRow(ctx, func(sid, _, _ int64) { sids = append(sids, sid) },
		`SELECT DISTINCT sk.space_id, 0, 0 FROM space_keys sk JOIN spaces sp ON sp.id=sk.space_id WHERE sk.version<sp.key_version`)
	if err != nil {
		return 0, err
	}
	var n int64
	for _, sid := range sids {
		// Under the space lock, so no upload commits a file with a version
		// while it is being removed.
		_, err := s.write(ctx, sid, 0, 0, func(w *writeTx) error {
			res, err := w.tx.ExecContext(ctx, `DELETE sk FROM space_keys sk JOIN spaces sp ON sp.id=sk.space_id
				WHERE sk.space_id=? AND sk.version<sp.key_version AND NOT EXISTS (SELECT 1 FROM files f
				WHERE f.space_id=sk.space_id AND f.key_version=sk.version AND f.deleted=0 AND f.is_dir=0)
				AND NOT EXISTS (SELECT 1 FROM file_versions v WHERE v.space_id=sk.space_id AND v.key_version=sk.version)`, sid)
			if err != nil {
				return err
			}
			d, _ := res.RowsAffected()
			n += d
			return nil
		})
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

// ---- files ----

const fileCols = `id, path, is_dir, size, cipher_size, mtime_ms, version, deleted, seq, content_mac, cipher_sha256, blob_id, key_version,
	compression`

// Compression of stored content, as the client declared it.
const (
	CompressionUnchecked = 0 // uploaded before compression: a client converts it
	CompressionZstd      = 1
	CompressionNone      = 2 // stored uncompressed, as it did not shrink
)

// FileRow is a file entry plus server-only fields.
type FileRow struct {
	proto.FileEntry
	BlobID      sql.NullString
	Compression int
}

func scanFile(row interface{ Scan(...any) error }) (*FileRow, error) {
	f := &FileRow{}
	err := row.Scan(&f.ID, &f.Path, &f.IsDir, &f.Size, &f.CipherSize, &f.MTime, &f.Version, &f.Deleted, &f.Seq,
		&f.ContentMAC, &f.CipherSHA256, &f.BlobID, &f.KeyVersion, &f.Compression)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return f, err
}

// Changes returns entries of a space with seq > since, oldest first.
func (s *Store) Changes(ctx context.Context, spaceID, since int64, limit int) (*proto.ChangesResponse, error) {
	// Read the space's seq BEFORE the rows: every row with a seq up to it is
	// committed and therefore returned below. Reading it afterwards could
	// skip rows committed between the two queries.
	var cur int64
	if err := s.DB.QueryRowContext(ctx, `SELECT change_seq FROM spaces WHERE id=?`, spaceID).Scan(&cur); err != nil {
		return nil, err
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT `+fileCols+` FROM files WHERE space_id=? AND seq>? ORDER BY seq LIMIT ?`,
		spaceID, since, limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	resp := &proto.ChangesResponse{Entries: []proto.FileEntry{}, Seq: since}
	for rows.Next() {
		f, err := scanFile(rows)
		if err != nil {
			return nil, err
		}
		if len(resp.Entries) == limit {
			resp.HasMore = true
			break
		}
		resp.Entries = append(resp.Entries, f.FileEntry)
		resp.Seq = f.Seq
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if !resp.HasMore {
		// Skip over seqs whose rows were rewritten with a newer seq.
		resp.Seq = max(resp.Seq, cur)
	}
	return resp, nil
}

func (s *Store) GetFileByID(ctx context.Context, spaceID, id int64) (*FileRow, error) {
	return scanFile(s.DB.QueryRowContext(ctx, `SELECT `+fileCols+` FROM files WHERE space_id=? AND id=?`, spaceID, id))
}

// writeTx is a transaction that holds the space row lock, so all writes to a
// space are serialised and get strictly increasing seq numbers.
type writeTx struct {
	ctx     context.Context
	tx      *sql.Tx
	spaceID int64
	seq     int64
	userID  int64
	devID   any
	// noVersion: replaced content is not kept as a version (re-encryption:
	// the same plaintext under a new key).
	noVersion bool
}

func (s *Store) write(ctx context.Context, spaceID, userID, deviceID int64, fn func(w *writeTx) error) (int64, error) {
	var seq int64
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		w := &writeTx{ctx: ctx, tx: tx, spaceID: spaceID, userID: userID}
		if deviceID != 0 {
			w.devID = deviceID
		}
		if err := tx.QueryRowContext(ctx, `SELECT change_seq FROM spaces WHERE id=? FOR UPDATE`, spaceID).Scan(&w.seq); err != nil {
			return err
		}
		start := w.seq
		if err := fn(w); err != nil {
			return err
		}
		seq = w.seq
		if w.seq == start {
			return nil
		}
		_, err := tx.ExecContext(ctx, `UPDATE spaces SET change_seq=? WHERE id=?`, w.seq, spaceID)
		return err
	})
	return seq, err
}

func (w *writeTx) get(p string) (*FileRow, error) {
	return scanFile(w.tx.QueryRowContext(w.ctx, `SELECT `+fileCols+` FROM files WHERE space_id=? AND path_hash=? FOR UPDATE`,
		w.spaceID, pathHash(p)))
}

// put inserts or overwrites the row at f.Path, bumping its version.
func (w *writeTx) put(cur *FileRow, f *FileRow) error {
	w.seq++
	f.Seq = w.seq
	if cur == nil {
		f.Version = 1
		res, err := w.tx.ExecContext(w.ctx, `INSERT INTO files(space_id, path, path_hash, is_dir, size, cipher_size, mtime_ms, blob_id,
			content_mac, cipher_sha256, key_version, compression, version, deleted, seq, modified_by_user, modified_by_device)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,1,?,?,?,?)`,
			w.spaceID, f.Path, pathHash(f.Path), f.IsDir, f.Size, f.CipherSize, f.MTime, f.BlobID, f.ContentMAC, f.CipherSHA256,
			keyVersion(f.KeyVersion), f.Compression, f.Deleted, f.Seq, w.userID, w.devID)
		if err != nil {
			return err
		}
		f.ID, _ = res.LastInsertId()
		return nil
	}
	f.ID = cur.ID
	f.Version = cur.Version + 1
	// The old content becomes a version (in the trash, if f deletes it),
	// unless it moved with f. The version keeps its blob alive.
	if cur.BlobID.Valid && cur.BlobID != f.BlobID && w.noVersion {
		if _, err := w.tx.ExecContext(w.ctx, `UPDATE blobs SET deleted_at=NOW(3) WHERE id=?
			AND NOT EXISTS (SELECT 1 FROM file_versions WHERE blob_id=?)`, cur.BlobID.String, cur.BlobID.String); err != nil {
			return err
		}
	} else if cur.BlobID.Valid && cur.BlobID != f.BlobID {
		if _, err := w.tx.ExecContext(w.ctx, `INSERT INTO file_versions(space_id, path, path_hash, version, size, cipher_size,
			mtime_ms, blob_id, content_mac, cipher_sha256, key_version, compression, deleted, modified_by_user, modified_by_device)
			SELECT space_id, path, path_hash, version, size, cipher_size, mtime_ms, blob_id, content_mac, cipher_sha256,
			key_version, compression, ?, modified_by_user, modified_by_device FROM files WHERE id=?`, f.Deleted, cur.ID); err != nil {
			return err
		}
	}
	_, err := w.tx.ExecContext(w.ctx, `UPDATE files SET is_dir=?, size=?, cipher_size=?, mtime_ms=?, blob_id=?, content_mac=?,
		cipher_sha256=?, key_version=?, compression=?, version=?, deleted=?, seq=?, modified_by_user=?, modified_by_device=? WHERE id=?`,
		f.IsDir, f.Size, f.CipherSize, f.MTime, f.BlobID, f.ContentMAC, f.CipherSHA256, keyVersion(f.KeyVersion), f.Compression, f.Version,
		f.Deleted, f.Seq, w.userID, w.devID, f.ID)
	return err
}

func keyVersion(v int64) int64 { return max(v, 1) }

// tombstone marks a live row deleted. keepBlob is set when the content moved
// to another path.
func (w *writeTx) tombstone(cur *FileRow, keepBlob bool) error {
	f := &FileRow{FileEntry: proto.FileEntry{Path: cur.Path, IsDir: cur.IsDir, Deleted: true, MTime: cur.MTime}}
	if keepBlob {
		// Detach the blob first so put does not mark it for deletion.
		cur.BlobID = sql.NullString{}
	}
	return w.put(cur, f)
}

// ensureDir makes p and all its parents live directories. All ancestors
// are read with one query, as this runs while the space is locked.
func (w *writeTx) ensureDir(p string) error {
	if p == "" {
		return nil
	}
	var chain []string // root-most first
	for a := p; a != ""; a = proto.Parent(a) {
		chain = append([]string{a}, chain...)
	}
	args := []any{w.spaceID}
	for _, a := range chain {
		args = append(args, pathHash(a))
	}
	rows, err := w.tx.QueryContext(w.ctx, `SELECT `+fileCols+` FROM files WHERE space_id=? AND path_hash IN (?`+
		strings.Repeat(",?", len(chain)-1)+`) FOR UPDATE`, args...)
	if err != nil {
		return err
	}
	existing := map[string]*FileRow{}
	for rows.Next() {
		f, err := scanFile(rows)
		if err != nil {
			rows.Close()
			return err
		}
		existing[f.Path] = f
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, a := range chain {
		cur := existing[a]
		if cur != nil && !cur.Deleted {
			if !cur.IsDir {
				return ErrConflict // a file is in the way
			}
			continue
		}
		if err := w.put(cur, &FileRow{FileEntry: proto.FileEntry{Path: a, IsDir: true}}); err != nil {
			return err
		}
	}
	return nil
}

// children returns the live rows strictly inside dir.
func (w *writeTx) children(dir string) ([]*FileRow, error) {
	rows, err := w.tx.QueryContext(w.ctx, `SELECT `+fileCols+` FROM files WHERE space_id=? AND deleted=0 AND path LIKE ? ORDER BY path FOR UPDATE`,
		w.spaceID, likeEscape(dir)+"/%")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*FileRow
	for rows.Next() {
		f, err := scanFile(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// Upload describes a verified blob to commit at a path.
type Upload struct {
	SpaceID, UserID, DeviceID int64
	Path                      string
	BaseVersion               int64
	Size, CipherSize, MTime   int64
	ContentMAC, CipherSHA256  string
	BlobID                    string
	VolumeID                  int64
	KeyVersion                int64 // 0: a client from before key versions
	Reencrypt                 bool  // same content under a new key: keep no version of the old
	Compression               int   // Compression* constant
}

// ErrKeyVersion rejects an upload encrypted with a key version the space no
// longer has (or, from an old client, once the space has a newer key).
var ErrKeyVersion = errors.New("unknown encryption key version")

// CommitUpload records an uploaded blob as the new content of a path.
// It fails with ErrConflict when the path changed since BaseVersion, or is a
// directory. A deleted (or missing) path is always accepted: an edit wins
// over a concurrent delete.
func (s *Store) CommitUpload(ctx context.Context, u Upload) (*proto.FileEntry, int64, error) {
	var out *FileRow
	seq, err := s.write(ctx, u.SpaceID, u.UserID, u.DeviceID, func(w *writeTx) error {
		w.noVersion = u.Reencrypt
		if err := w.ensureDir(proto.Parent(u.Path)); err != nil {
			return err
		}
		cur, err := w.get(u.Path)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		if cur != nil && !cur.Deleted && (cur.IsDir || cur.Version != u.BaseVersion) {
			return ErrConflict
		}
		kv := u.KeyVersion
		if kv == 0 {
			// Old clients know only one key: fine until the space is re-encrypted.
			var cur int64
			if err := w.tx.QueryRowContext(ctx, `SELECT key_version FROM spaces WHERE id=?`, u.SpaceID).Scan(&cur); err != nil {
				return err
			}
			if cur != 1 {
				return ErrKeyVersion
			}
			kv = 1
		} else {
			var n int
			if err := w.tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM space_keys WHERE space_id=? AND version=?`, u.SpaceID, kv).Scan(&n); err != nil {
				return err
			}
			if n == 0 {
				return ErrKeyVersion
			}
		}
		if _, err := w.tx.ExecContext(ctx, `INSERT INTO blobs(id, volume_id, size, cipher_sha256) VALUES (?,?,?,?)`,
			u.BlobID, u.VolumeID, u.CipherSize, u.CipherSHA256); err != nil {
			return err
		}
		out = &FileRow{FileEntry: proto.FileEntry{Path: u.Path, Size: u.Size, CipherSize: u.CipherSize, MTime: u.MTime,
			ContentMAC: u.ContentMAC, CipherSHA256: u.CipherSHA256, KeyVersion: kv}, BlobID: sql.NullString{String: u.BlobID, Valid: true},
			Compression: u.Compression}
		return w.put(cur, out)
	})
	if err != nil {
		return nil, 0, err
	}
	return &out.FileEntry, seq, nil
}

// Delete removes a path (and everything below it, for a directory).
// Deleting a missing or already deleted path succeeds. For a file,
// baseVersion must match unless it is 0.
func (s *Store) Delete(ctx context.Context, spaceID, userID, deviceID int64, p string, baseVersion int64) (int64, error) {
	return s.write(ctx, spaceID, userID, deviceID, func(w *writeTx) error {
		cur, err := w.get(p)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if cur.Deleted {
			return nil
		}
		if !cur.IsDir && baseVersion != 0 && cur.Version != baseVersion {
			return ErrConflict
		}
		if cur.IsDir {
			kids, err := w.children(p)
			if err != nil {
				return err
			}
			for _, k := range kids {
				if err := w.tombstone(k, false); err != nil {
					return err
				}
			}
		}
		return w.tombstone(cur, false)
	})
}

// Mkdir creates a directory and its parents.
func (s *Store) Mkdir(ctx context.Context, spaceID, userID, deviceID int64, p string) (int64, error) {
	return s.write(ctx, spaceID, userID, deviceID, func(w *writeTx) error { return w.ensureDir(p) })
}

// Move renames a file or directory without copying content. The target must
// not exist (as a live entry). It returns the entries at the destination.
func (s *Store) Move(ctx context.Context, spaceID, userID, deviceID int64, from, to string, baseVersion int64) ([]proto.FileEntry, int64, error) {
	if from == to || proto.IsUnder(to, from) {
		return nil, 0, ErrConflict
	}
	var out []proto.FileEntry
	seq, err := s.write(ctx, spaceID, userID, deviceID, func(w *writeTx) error {
		src, err := w.get(from)
		if err != nil {
			return err
		}
		if src.Deleted {
			return ErrNotFound
		}
		if !src.IsDir && baseVersion != 0 && src.Version != baseVersion {
			return ErrConflict
		}
		if err := w.ensureDir(proto.Parent(to)); err != nil {
			return err
		}
		items := []*FileRow{src}
		if src.IsDir {
			kids, err := w.children(from)
			if err != nil {
				return err
			}
			items = append(items, kids...)
		}
		for _, it := range items {
			dst := to + strings.TrimPrefix(it.Path, from)
			cur, err := w.get(dst)
			if err != nil && !errors.Is(err, ErrNotFound) {
				return err
			}
			if cur != nil && !cur.Deleted {
				if it.IsDir && cur.IsDir {
					continue // merge into an existing directory
				}
				return ErrConflict
			}
			moved := &FileRow{FileEntry: it.FileEntry, BlobID: it.BlobID, Compression: it.Compression}
			moved.Path = dst
			if err := w.put(cur, moved); err != nil {
				return err
			}
			out = append(out, moved.FileEntry)
		}
		// Tombstone sources deepest first; blobs moved with the entries.
		for i := len(items) - 1; i >= 0; i-- {
			if err := w.tombstone(items[i], true); err != nil {
				return err
			}
		}
		return nil
	})
	return out, seq, err
}

func likeEscape(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}
