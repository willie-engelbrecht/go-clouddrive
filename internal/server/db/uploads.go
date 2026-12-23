package db

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// UploadSession is a resumable upload in progress: Upload says what to
// commit once all of the encrypted data arrived.
type UploadSession struct {
	ID string
	Upload
	CreatedAt time.Time
}

func (s *Store) CreateUploadSession(ctx context.Context, id string, u Upload) error {
	var dev any
	if u.DeviceID != 0 {
		dev = u.DeviceID
	}
	_, err := s.DB.ExecContext(ctx, `INSERT INTO upload_sessions(id, user_id, device_id, space_id, volume_id, path, base_version,
		size, cipher_size, mtime_ms, content_mac, cipher_sha256, key_version, reencrypt, compression) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		id, u.UserID, dev, u.SpaceID, u.VolumeID, u.Path, u.BaseVersion, u.Size, u.CipherSize, u.MTime, u.ContentMAC,
		u.CipherSHA256, u.KeyVersion, u.Reencrypt, u.Compression)
	return err
}

// GetUploadSession returns a session of userID in spaceID.
func (s *Store) GetUploadSession(ctx context.Context, id string, userID, spaceID int64) (*UploadSession, error) {
	u := &UploadSession{ID: id}
	var dev sql.NullInt64
	err := s.DB.QueryRowContext(ctx, `SELECT user_id, device_id, space_id, volume_id, path, base_version, size, cipher_size,
		mtime_ms, content_mac, cipher_sha256, key_version, reencrypt, compression, created_at FROM upload_sessions
		WHERE id=? AND user_id=? AND space_id=?`,
		id, userID, spaceID).Scan(&u.UserID, &dev, &u.SpaceID, &u.VolumeID, &u.Path, &u.BaseVersion, &u.Size, &u.CipherSize,
		&u.MTime, &u.ContentMAC, &u.CipherSHA256, &u.KeyVersion, &u.Reencrypt, &u.Compression, &u.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	u.DeviceID = dev.Int64
	return u, err
}

func (s *Store) DeleteUploadSession(ctx context.Context, id string) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM upload_sessions WHERE id=?`, id)
	return err
}

// ExpiredUploadSessions deletes sessions started before cutoff and returns
// them, so their partial files can be removed.
func (s *Store) ExpiredUploadSessions(ctx context.Context, cutoff time.Time) ([]UploadSession, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id, volume_id FROM upload_sessions WHERE created_at<?`, cutoff.UTC())
	if err != nil {
		return nil, err
	}
	var out []UploadSession
	for rows.Next() {
		var u UploadSession
		if err := rows.Scan(&u.ID, &u.VolumeID); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, u)
	}
	rows.Close()
	for _, u := range out {
		if err := s.DeleteUploadSession(ctx, u.ID); err != nil {
			return nil, err
		}
	}
	return out, rows.Err()
}

// FileVersionAt returns the version of the live file at path, or 0.
func (s *Store) FileVersionAt(ctx context.Context, spaceID int64, path string) (version int64, isDir bool, err error) {
	err = s.DB.QueryRowContext(ctx, `SELECT version, is_dir FROM files WHERE space_id=? AND path_hash=? AND deleted=0`,
		spaceID, pathHash(path)).Scan(&version, &isDir)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	return version, isDir, err
}
