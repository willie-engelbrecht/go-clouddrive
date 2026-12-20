package db

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// S3Backup says where and how the server backs up to S3 storage.
type S3Backup struct {
	Enabled              bool // back up daily
	Endpoint             string
	Region               string
	Bucket               string
	Folder               string
	AccessKey, SecretKey string
	Keep                 int
	LimitGB              float64      // 0 = no limit
	LastOK               sql.NullTime // start of the last backup that succeeded
	State                string       // JSON written by that backup, "" = none
}

// GetS3Backup returns the S3 backup settings, or nil if it is not set up.
func (s *Store) GetS3Backup(ctx context.Context) (*S3Backup, error) {
	var b S3Backup
	err := s.DB.QueryRowContext(ctx, `SELECT enabled, endpoint, region, bucket, folder, access_key, secret_key, keep_count, limit_gb, last_ok, state
		FROM s3_backup WHERE id=1`).
		Scan(&b.Enabled, &b.Endpoint, &b.Region, &b.Bucket, &b.Folder, &b.AccessKey, &b.SecretKey, &b.Keep, &b.LimitGB, &b.LastOK, &b.State)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &b, nil
}

// SaveS3Backup stores the settings. Pointing them at another place forgets
// the last backup, so that one is made there soon.
func (s *Store) SaveS3Backup(ctx context.Context, b *S3Backup) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM s3_backup WHERE id=1 AND NOT (endpoint=? AND bucket=? AND folder=?)`,
			b.Endpoint, b.Bucket, b.Folder); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO s3_backup(id, enabled, endpoint, region, bucket, folder, access_key, secret_key, keep_count, limit_gb, state)
			VALUES (1,?,?,?,?,?,?,?,?,?,'') ON DUPLICATE KEY UPDATE enabled=VALUES(enabled), region=VALUES(region),
			access_key=VALUES(access_key), secret_key=VALUES(secret_key), keep_count=VALUES(keep_count), limit_gb=VALUES(limit_gb)`,
			b.Enabled, b.Endpoint, b.Region, b.Bucket, b.Folder, b.AccessKey, b.SecretKey, b.Keep, b.LimitGB)
		return err
	})
}

// FinishS3Backup records a backup made with settings b, unless they point
// elsewhere by now.
func (s *Store) FinishS3Backup(ctx context.Context, b *S3Backup, start time.Time, state string) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE s3_backup SET last_ok=?, state=? WHERE id=1 AND endpoint=? AND bucket=? AND folder=?`,
		start.UTC(), state, b.Endpoint, b.Bucket, b.Folder)
	return err
}
