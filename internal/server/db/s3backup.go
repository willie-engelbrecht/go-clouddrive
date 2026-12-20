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
	Keep                 int          // newest snapshots, and days with one, to keep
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

// SpaceCopy is what makes a shared space or vault: its kind, the keys of its
// members and their recovery copies.
type SpaceCopy struct {
	Name       string
	Owner      int64
	Vault      bool
	KeyVersion int64
	Members    []CopyMember
	Keys       []CopyKey
}

// CopyMember is a member of a SpaceCopy.
type CopyMember struct {
	User     int64
	Role     string
	Recovery []byte // a vault's key for the member's recovery key
}

// CopyKey is a member's copy of a space key, as stored: wrapped by their
// master key, or sealed to them (and for vaults, locked by the password).
type CopyKey struct {
	User, Version int64
	Wrapped       []byte
	Sealed        bool
}

// SpaceCopyOf reads what makes a shared space.
func (s *Store) SpaceCopyOf(ctx context.Context, spaceID int64) (*SpaceCopy, error) {
	c := &SpaceCopy{}
	var kind string
	err := s.DB.QueryRowContext(ctx, `SELECT name, owner_user_id, vault, key_version, kind FROM spaces WHERE id=?`, spaceID).
		Scan(&c.Name, &c.Owner, &c.Vault, &c.KeyVersion, &kind)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if kind != "shared" {
		return nil, ErrBadShare
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT user_id, role, vault_recovery FROM space_members WHERE space_id=?`, spaceID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var m CopyMember
		if err := rows.Scan(&m.User, &m.Role, &m.Recovery); err != nil {
			rows.Close()
			return nil, err
		}
		c.Members = append(c.Members, m)
	}
	rows.Close()
	rows, err = s.DB.QueryContext(ctx, `SELECT user_id, version, wrapped_key, sealed FROM space_keys WHERE space_id=?`, spaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var k CopyKey
		if err := rows.Scan(&k.User, &k.Version, &k.Wrapped, &k.Sealed); err != nil {
			return nil, err
		}
		c.Keys = append(c.Keys, k)
	}
	return c, rows.Err()
}

// CreateSpaceCopy makes a new shared space or vault from c, with the members
// of c that still exist; the owner must. Their keys are copied as they are,
// so the server never needs to open them. It returns the new space and its
// members.
func (s *Store) CreateSpaceCopy(ctx context.Context, c *SpaceCopy) (int64, []int64, error) {
	var id int64
	var members []int64
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		exists := func(uid int64) (bool, error) {
			var n int
			err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE id=?`, uid).Scan(&n)
			return n > 0, err
		}
		if ok, err := exists(c.Owner); err != nil || !ok {
			if err == nil {
				err = errors.New("its owner no longer exists")
			}
			return err
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO spaces(owner_user_id, name, kind, vault, key_version) VALUES (?,?,'shared',?,?)`,
			c.Owner, c.Name, c.Vault, max(c.KeyVersion, 1))
		if err != nil {
			return err
		}
		id, _ = res.LastInsertId()
		have := map[int64]bool{}
		for _, m := range c.Members {
			ok, err := exists(m.User)
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO space_members(space_id, user_id, role, vault_recovery) VALUES (?,?,?,?)`,
				id, m.User, m.Role, nilIfEmpty(m.Recovery)); err != nil {
				return err
			}
			have[m.User] = true
			members = append(members, m.User)
		}
		for _, k := range c.Keys {
			if !have[k.User] {
				continue
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO space_keys(space_id, user_id, version, wrapped_key, sealed) VALUES (?,?,?,?,?)`,
				id, k.User, k.Version, k.Wrapped, k.Sealed); err != nil {
				return err
			}
		}
		if !have[c.Owner] {
			return errors.New("its owner is not among its members")
		}
		return nil
	})
	return id, members, err
}
