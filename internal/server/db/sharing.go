package db

import (
	"context"
	"database/sql"
	"errors"

	"go-clouddrive/internal/shared/proto"
)

// Errors of sharing operations; their text is shown to the user.
var (
	ErrNotEmpty    = errors.New("the shared folder still has files; move them out or delete them first")
	ErrNoPublicKey = errors.New("this user has not set up sharing yet: they need to sign in once, or create a recovery key in Settings")
	ErrBadShare    = errors.New("bad sharing request")
)

// CreateShare makes a shared space owned by userID. wrappedKey is its key
// wrapped by the owner's master key.
func (s *Store) CreateShare(ctx context.Context, userID int64, name string, wrappedKey []byte) (*proto.Space, error) {
	sp := &proto.Space{Name: name, Kind: "shared", Role: "owner"}
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `INSERT INTO spaces(owner_user_id, name, kind) VALUES (?,?,'shared')`, userID, name)
		if err != nil {
			return err
		}
		sp.ID, _ = res.LastInsertId()
		if _, err := tx.ExecContext(ctx, `INSERT INTO space_members(space_id, user_id, role) VALUES (?,?,'owner')`, sp.ID, userID); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO space_keys(space_id, user_id, version, wrapped_key) VALUES (?,?,1,?)`, sp.ID, userID, wrappedKey)
		return err
	})
	return sp, err
}

// PublicKey returns the key others seal space keys to for this user.
func (s *Store) PublicKey(ctx context.Context, username string) ([]byte, error) {
	var key []byte
	err := s.DB.QueryRowContext(ctx, `SELECT public_key FROM users WHERE username=? AND disabled=0`, username).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err == nil && len(key) == 0 {
		err = ErrNoPublicKey
	}
	return key, err
}

// Members lists who has access to a space, the owner first.
func (s *Store) Members(ctx context.Context, spaceID int64) ([]proto.Member, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT u.id, u.username, m.role FROM space_members m JOIN users u ON u.id=m.user_id
		WHERE m.space_id=? ORDER BY m.role<>'owner', u.username`, spaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []proto.Member{}
	for rows.Next() {
		var m proto.Member
		if err := rows.Scan(&m.UserID, &m.Username, &m.Role); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// lockShare locks a shared space and returns its current key version.
func lockShare(ctx context.Context, tx *sql.Tx, spaceID int64) (int64, error) {
	var kind string
	var ver int64
	err := tx.QueryRowContext(ctx, `SELECT kind, key_version FROM spaces WHERE id=? FOR UPDATE`, spaceID).Scan(&kind, &ver)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	if err == nil && kind != "shared" {
		err = ErrBadShare // a personal space is never shared
	}
	return ver, err
}

// AddMember gives a user access to a shared space, with its keys sealed to
// their public key, or changes the role of a member. It returns the user.
func (s *Store) AddMember(ctx context.Context, spaceID int64, username, role string, sealed map[int64][]byte) (int64, error) {
	if role != "editor" && role != "viewer" {
		return 0, ErrBadShare
	}
	var uid int64
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		ver, err := lockShare(ctx, tx, spaceID)
		if err != nil {
			return err
		}
		err = tx.QueryRowContext(ctx, `SELECT id FROM users WHERE username=? AND disabled=0`, username).Scan(&uid)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		var cur string
		err = tx.QueryRowContext(ctx, `SELECT role FROM space_members WHERE space_id=? AND user_id=?`, spaceID, uid).Scan(&cur)
		if err == nil {
			if cur == "owner" {
				return ErrBadShare
			}
			_, err = tx.ExecContext(ctx, `UPDATE space_members SET role=? WHERE space_id=? AND user_id=?`, role, spaceID, uid)
			return err
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if len(sealed[ver]) == 0 {
			return ErrBadShare
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO space_members(space_id, user_id, role) VALUES (?,?,?)`, spaceID, uid, role); err != nil {
			return err
		}
		for v, key := range sealed {
			if _, err := tx.ExecContext(ctx, `INSERT INTO space_keys(space_id, user_id, version, wrapped_key, sealed) VALUES (?,?,?,?,1)`,
				spaceID, uid, v, key); err != nil {
				return err
			}
		}
		return nil
	})
	return uid, err
}

// RemoveMember takes a user's access to a shared space away. The owner
// cannot be removed.
func (s *Store) RemoveMember(ctx context.Context, spaceID, userID int64) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := lockShare(ctx, tx, spaceID); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM space_members WHERE space_id=? AND user_id=? AND role<>'owner'`, spaceID, userID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM space_keys WHERE space_id=? AND user_id=?`, spaceID, userID)
		return err
	})
}

// DeleteShare removes a shared space that has no files left, with its
// trash and earlier versions.
func (s *Store) DeleteShare(ctx context.Context, spaceID int64) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := lockShare(ctx, tx, spaceID); err != nil {
			return err
		}
		var files int64
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM files WHERE space_id=? AND deleted=0 AND is_dir=0`, spaceID).Scan(&files); err != nil {
			return err
		}
		if files > 0 {
			return ErrNotEmpty
		}
		if _, err := tx.ExecContext(ctx, `UPDATE blobs b JOIN file_versions v ON v.blob_id=b.id SET b.deleted_at=NOW(3)
			WHERE v.space_id=?`, spaceID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM spaces WHERE id=?`, spaceID)
		return err
	})
}
