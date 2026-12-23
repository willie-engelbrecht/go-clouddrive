package db

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"go-clouddrive/internal/shared/proto"
)

const versionCols = `v.id, v.path, v.version, v.size, v.mtime_ms, v.replaced_at, v.deleted, COALESCE(d.name, '')`

func scanVersions(rows *sql.Rows) ([]proto.FileVersion, error) {
	defer rows.Close()
	out := []proto.FileVersion{}
	for rows.Next() {
		var v proto.FileVersion
		var at time.Time
		if err := rows.Scan(&v.ID, &v.Path, &v.Version, &v.Size, &v.MTime, &at, &v.Deleted, &v.Device); err != nil {
			return nil, err
		}
		v.ReplacedAt = at.UnixMilli()
		out = append(out, v)
	}
	return out, rows.Err()
}

// Versions lists the kept earlier contents of a path, newest first.
func (s *Store) Versions(ctx context.Context, spaceID int64, path string) ([]proto.FileVersion, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+versionCols+` FROM file_versions v LEFT JOIN devices d ON d.id=v.modified_by_device
		WHERE v.space_id=? AND v.path_hash=? ORDER BY v.id DESC`, spaceID, pathHash(path))
	if err != nil {
		return nil, err
	}
	return scanVersions(rows)
}

// Trash lists deleted files that can still be restored: for each path that
// is deleted now, the content it had when it was deleted. q filters by a
// case-insensitive part of the path; newest deletions first.
func (s *Store) Trash(ctx context.Context, spaceID int64, q string, limit int) ([]proto.FileVersion, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+versionCols+` FROM file_versions v
		JOIN files f ON f.space_id=v.space_id AND f.path_hash=v.path_hash
		LEFT JOIN devices d ON d.id=v.modified_by_device
		WHERE v.space_id=? AND v.deleted=1 AND f.deleted=1 AND LOWER(v.path) LIKE ?
		AND v.id=(SELECT MAX(v2.id) FROM file_versions v2 WHERE v2.space_id=v.space_id AND v2.path_hash=v.path_hash)
		ORDER BY v.replaced_at DESC, v.path LIMIT ?`, spaceID, "%"+likeEscape(strings.ToLower(q))+"%", limit)
	if err != nil {
		return nil, err
	}
	return scanVersions(rows)
}

// Restore makes a kept version the current content of its path (or of to,
// if set). The content it replaces becomes a version itself, so a restore
// can be undone.
func (s *Store) Restore(ctx context.Context, spaceID, userID, deviceID, versionID int64, to string) (*proto.FileEntry, int64, error) {
	var out *FileRow
	seq, err := s.write(ctx, spaceID, userID, deviceID, func(w *writeTx) error {
		v := &FileRow{}
		err := w.tx.QueryRowContext(ctx, `SELECT path, size, cipher_size, mtime_ms, blob_id, content_mac, cipher_sha256, key_version,
			compression FROM file_versions WHERE id=? AND space_id=?`, versionID, spaceID).Scan(&v.Path, &v.Size, &v.CipherSize, &v.MTime,
			&v.BlobID, &v.ContentMAC, &v.CipherSHA256, &v.KeyVersion, &v.Compression)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if to != "" {
			v.Path = to
		}
		if err := w.ensureDir(proto.Parent(v.Path)); err != nil {
			return err
		}
		cur, err := w.get(v.Path)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		if cur != nil && !cur.Deleted && cur.IsDir {
			return ErrConflict
		}
		out = v
		return w.put(cur, out)
	})
	if err != nil {
		return nil, 0, err
	}
	return &out.FileEntry, seq, nil
}

// PurgeVersions deletes versions replaced before cutoff and marks blobs no
// file or version uses any more for garbage collection.
func (s *Store) PurgeVersions(ctx context.Context, cutoff time.Time) (int64, error) {
	var total int64
	for {
		var n int64
		err := s.inTx(ctx, func(tx *sql.Tx) error {
			rows, err := tx.QueryContext(ctx, `SELECT id, blob_id FROM file_versions WHERE replaced_at<? ORDER BY id LIMIT 500 FOR UPDATE`, cutoff.UTC())
			if err != nil {
				return err
			}
			ids, blobs, err := versionBlobs(rows)
			if err != nil || len(ids) == 0 {
				return err
			}
			n = int64(len(ids))
			return dropVersions(ctx, tx, ids, blobs)
		})
		total += n
		if err != nil || n < 500 {
			return total, err
		}
	}
}

// versionBlobs reads rows of version id and blob id.
func versionBlobs(rows *sql.Rows) (ids []any, blobs map[string]bool, err error) {
	defer rows.Close()
	blobs = map[string]bool{}
	for rows.Next() {
		var id int64
		var blob string
		if err := rows.Scan(&id, &blob); err != nil {
			return nil, nil, err
		}
		ids = append(ids, id)
		blobs[blob] = true
	}
	return ids, blobs, rows.Err()
}

// dropVersions deletes versions and marks their blobs for garbage
// collection unless a file or another version uses them.
func dropVersions(ctx context.Context, tx *sql.Tx, ids []any, blobs map[string]bool) error {
	marks := strings.Repeat(",?", len(ids)-1)
	if _, err := tx.ExecContext(ctx, `DELETE FROM file_versions WHERE id IN (?`+marks+`)`, ids...); err != nil {
		return err
	}
	for b := range blobs {
		if _, err := tx.ExecContext(ctx, `UPDATE blobs SET deleted_at=NOW(3) WHERE id=? AND deleted_at IS NULL
			AND NOT EXISTS (SELECT 1 FROM files WHERE blob_id=?) AND NOT EXISTS (SELECT 1 FROM file_versions WHERE blob_id=?)`,
			b, b, b); err != nil {
			return err
		}
	}
	return nil
}

// DeleteForever removes a deleted file from the trash, with every earlier
// version of it. versionID is the trash entry.
func (s *Store) DeleteForever(ctx context.Context, spaceID, versionID int64) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		var seq int64 // lock the space, so the file is not restored meanwhile
		if err := tx.QueryRowContext(ctx, `SELECT change_seq FROM spaces WHERE id=? FOR UPDATE`, spaceID).Scan(&seq); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT v.id, v.blob_id FROM file_versions t
			JOIN files f ON f.space_id=t.space_id AND f.path_hash=t.path_hash AND f.deleted=1
			JOIN file_versions v ON v.space_id=t.space_id AND v.path_hash=t.path_hash
			WHERE t.id=? AND t.space_id=?`, versionID, spaceID)
		if err != nil {
			return err
		}
		ids, blobs, err := versionBlobs(rows)
		if err != nil {
			return err
		}
		if len(ids) == 0 {
			return ErrNotFound
		}
		return dropVersions(ctx, tx, ids, blobs)
	})
}
