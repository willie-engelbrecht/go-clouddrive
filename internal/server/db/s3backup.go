package db

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// S3Backup says where and how the server backs up to S3 storage.
type S3Backup struct {
	Enabled              bool   // back up on Schedule
	Schedule             string // daily | continuous
	DailyAt              int    // minutes after midnight, server time
	BackupKey            string // encrypts the backups
	Endpoint             string
	Region               string
	Bucket               string
	Folder               string
	AccessKey, SecretKey string
	Keep                 int          // days with a snapshot to keep
	LimitGB              float64      // 0 = no limit
	LastOK               sql.NullTime // start of the last backup that succeeded
	State                string       // JSON written by that backup, "" = none
}

// GetS3Backup returns the S3 backup settings, or nil if it is not set up.
func (s *Store) GetS3Backup(ctx context.Context) (*S3Backup, error) {
	var b S3Backup
	err := s.DB.QueryRowContext(ctx, `SELECT enabled, schedule, daily_at, backup_key, endpoint, region, bucket, folder, access_key, secret_key, keep_count, limit_gb, last_ok, state
		FROM s3_backup WHERE id=1`).
		Scan(&b.Enabled, &b.Schedule, &b.DailyAt, &b.BackupKey, &b.Endpoint, &b.Region, &b.Bucket, &b.Folder, &b.AccessKey, &b.SecretKey, &b.Keep, &b.LimitGB, &b.LastOK, &b.State)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &b, nil
}

// SaveS3Backup stores the settings. Pointing them at another place, or using
// another key, forgets the last backup, so that one is made soon.
func (s *Store) SaveS3Backup(ctx context.Context, b *S3Backup) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM s3_backup WHERE id=1 AND NOT (endpoint=? AND bucket=? AND folder=? AND backup_key=?)`,
			b.Endpoint, b.Bucket, b.Folder, b.BackupKey); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO s3_backup(id, enabled, schedule, daily_at, backup_key, endpoint, region, bucket, folder, access_key, secret_key, keep_count, limit_gb, state)
			VALUES (1,?,?,?,?,?,?,?,?,?,?,?,?,'') ON DUPLICATE KEY UPDATE enabled=VALUES(enabled), schedule=VALUES(schedule),
			daily_at=VALUES(daily_at), region=VALUES(region),
			access_key=VALUES(access_key), secret_key=VALUES(secret_key), keep_count=VALUES(keep_count), limit_gb=VALUES(limit_gb)`,
			b.Enabled, b.Schedule, b.DailyAt, b.BackupKey, b.Endpoint, b.Region, b.Bucket, b.Folder, b.AccessKey, b.SecretKey, b.Keep, b.LimitGB)
		return err
	})
}

// FinishS3Backup records a backup made with settings b, unless they point
// elsewhere by now.
func (s *Store) FinishS3Backup(ctx context.Context, b *S3Backup, start time.Time, state string) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE s3_backup SET last_ok=?, state=? WHERE id=1 AND endpoint=? AND bucket=? AND folder=? AND backup_key=?`,
		start.UTC(), state, b.Endpoint, b.Bucket, b.Folder, b.BackupKey)
	return err
}

// SpaceInfo describes a space for the administrator.
type SpaceInfo struct {
	ID      int64
	Name    string
	Kind    string // personal | shared
	Vault   bool
	Owner   string
	OwnerID int64
	Files   int64
}

// ListAllSpaces returns every space with its owner's name.
func (s *Store) ListAllSpaces(ctx context.Context) ([]SpaceInfo, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT sp.id, sp.name, sp.kind, sp.vault, u.username, u.id,
		(SELECT COUNT(*) FROM files f WHERE f.space_id=sp.id AND f.deleted=0 AND f.is_dir=0)
		FROM spaces sp JOIN users u ON u.id=sp.owner_user_id ORDER BY u.username, sp.kind DESC, sp.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SpaceInfo
	for rows.Next() {
		var i SpaceInfo
		if err := rows.Scan(&i.ID, &i.Name, &i.Kind, &i.Vault, &i.Owner, &i.OwnerID, &i.Files); err != nil {
			return nil, err
		}
		out = append(out, i)
	}
	return out, rows.Err()
}

// Migrate applies migrations that are not applied yet, as Open does.
func (s *Store) Migrate(ctx context.Context) error { return s.migrate(ctx) }

// PathLive reports whether a live file or folder exists at p in a space.
func (s *Store) PathLive(ctx context.Context, spaceID int64, p string) (bool, error) {
	var n int
	err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM files WHERE space_id=? AND path_hash=? AND deleted=0`, spaceID, pathHash(p)).Scan(&n)
	return n > 0, err
}
