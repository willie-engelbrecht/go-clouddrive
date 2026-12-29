package db

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"golang.org/x/crypto/bcrypt"
)

type User struct {
	ID           int64
	Username     string
	Role         string
	Disabled     bool
	ReadOnly     bool
	QuotaBytes   int64
	HasKeys      bool
	CreatedAt    time.Time
	UsedBytes    int64 // filled by ListUsers
	FileCount    int64 // filled by ListUsers
	DeviceCount  int64 // filled by ListUsers
	HasRecovery  bool
	OldKeyFiles  int64 // filled by ListUsers: files still waiting to be re-encrypted
	KeyChange    string
	CloudBackup  bool // the cloud backup includes the files of the spaces the user owns
	passwordHash sql.NullString
}

const userCols = `id, username, role, disabled, read_only, quota_bytes, wrapped_master_key IS NOT NULL, created_at, password_hash, key_change_requested,
	recovery_wrapped_master_key IS NOT NULL, s3_backup`

func scanUser(row interface{ Scan(...any) error }) (*User, error) {
	u := &User{}
	err := row.Scan(&u.ID, &u.Username, &u.Role, &u.Disabled, &u.ReadOnly, &u.QuotaBytes, &u.HasKeys, &u.CreatedAt, &u.passwordHash, &u.KeyChange, &u.HasRecovery, &u.CloudBackup)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return u, err
}

// CreateUser creates a user together with their personal space.
func (s *Store) CreateUser(ctx context.Context, username, role string, quota int64) (*User, error) {
	var id int64
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `INSERT INTO users(username, role, quota_bytes) VALUES (?,?,?)`, username, role, quota)
		if isDuplicate(err) {
			return ErrExists
		}
		if err != nil {
			return err
		}
		id, _ = res.LastInsertId()
		res, err = tx.ExecContext(ctx, `INSERT INTO spaces(owner_user_id, name, kind) VALUES (?, 'My Drive', 'personal')`, id)
		if err != nil {
			return err
		}
		sid, _ := res.LastInsertId()
		_, err = tx.ExecContext(ctx, `INSERT INTO space_members(space_id, user_id, role) VALUES (?,?, 'owner')`, sid, id)
		return err
	})
	if err != nil {
		return nil, err
	}
	return s.GetUser(ctx, id)
}

func (s *Store) GetUser(ctx context.Context, id int64) (*User, error) {
	return scanUser(s.DB.QueryRowContext(ctx, `SELECT `+userCols+` FROM users WHERE id=?`, id))
}

func (s *Store) GetUserByName(ctx context.Context, username string) (*User, error) {
	return scanUser(s.DB.QueryRowContext(ctx, `SELECT `+userCols+` FROM users WHERE username=?`, username))
}

// ListUsers returns all users with usage statistics.
func (s *Store) ListUsers(ctx context.Context) ([]*User, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+userCols+`,
		(SELECT COALESCE(SUM(f.size),0) FROM files f JOIN spaces sp ON sp.id=f.space_id WHERE sp.owner_user_id=users.id AND f.deleted=0),
		(SELECT COUNT(*) FROM files f JOIN spaces sp ON sp.id=f.space_id WHERE sp.owner_user_id=users.id AND f.deleted=0 AND f.is_dir=0),
		(SELECT COUNT(*) FROM devices d WHERE d.user_id=users.id AND d.revoked=0),
		(SELECT COUNT(*) FROM files f JOIN spaces sp ON sp.id=f.space_id WHERE sp.owner_user_id=users.id AND f.deleted=0 AND f.is_dir=0
			AND f.key_version<sp.key_version)
		FROM users ORDER BY username`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*User
	for rows.Next() {
		u := &User{}
		if err := rows.Scan(&u.ID, &u.Username, &u.Role, &u.Disabled, &u.ReadOnly, &u.QuotaBytes, &u.HasKeys, &u.CreatedAt, &u.passwordHash,
			&u.KeyChange, &u.HasRecovery, &u.CloudBackup, &u.UsedBytes, &u.FileCount, &u.DeviceCount, &u.OldKeyFiles); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func (s *Store) UpdateUser(ctx context.Context, id int64, role string, disabled, readOnly, cloudBackup bool, quota int64) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE users SET role=?, disabled=?, read_only=?, s3_backup=?, quota_bytes=? WHERE id=?`,
		role, disabled, readOnly, cloudBackup, quota, id)
	if err == nil && disabled {
		_, err = s.DB.ExecContext(ctx, `DELETE FROM sessions WHERE user_id=?`, id)
	}
	return err
}

// DeleteUser removes a user and, through cascades, their spaces, files,
// tokens, devices and sessions. Their blobs are marked for garbage collection.
func (s *Store) DeleteUser(ctx context.Context, id int64) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if err := releaseOwnedBlobs(ctx, tx, id); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM users WHERE id=?`, id)
		return err
	})
}

// releaseOwnedBlobs marks every blob of the user's spaces, current or kept
// as a version, for garbage collection.
func releaseOwnedBlobs(ctx context.Context, tx *sql.Tx, userID int64) error {
	if _, err := tx.ExecContext(ctx, `UPDATE blobs b JOIN files f ON f.blob_id=b.id JOIN spaces sp ON sp.id=f.space_id
		SET b.deleted_at=NOW(3) WHERE sp.owner_user_id=?`, userID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE blobs b JOIN file_versions v ON v.blob_id=b.id JOIN spaces sp ON sp.id=v.space_id
		SET b.deleted_at=NOW(3) WHERE sp.owner_user_id=?`, userID)
	return err
}

// ResetKeys forgets a user's encryption keys and deletes all their files.
// Used when the passphrase is lost: the data cannot be decrypted any more.
func (s *Store) ResetKeys(ctx context.Context, id int64) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if err := releaseOwnedBlobs(ctx, tx, id); err != nil {
			return err
		}
		// Shared folders cannot outlive the keys: the user's own go (their
		// files are released above), and they leave those of others.
		if _, err := tx.ExecContext(ctx, `DELETE FROM spaces WHERE owner_user_id=? AND kind='shared'`, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM space_members WHERE user_id=? AND role<>'owner'`, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE f FROM files f JOIN spaces sp ON sp.id=f.space_id WHERE sp.owner_user_id=?`, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE v FROM file_versions v JOIN spaces sp ON sp.id=v.space_id WHERE sp.owner_user_id=?`, id); err != nil {
			return err
		}
		// Bump the seq so devices notice; they will see an empty space.
		if _, err := tx.ExecContext(ctx, `UPDATE spaces SET change_seq=change_seq+1 WHERE owner_user_id=?`, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE space_members SET wrapped_space_key=NULL WHERE user_id=?`, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM space_keys WHERE user_id=?`, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE spaces SET key_version=1 WHERE owner_user_id=?`, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE user_id=? AND device_id IS NOT NULL`, id); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE users SET key_salt=NULL, wrapped_master_key=NULL, key_epoch=key_epoch+1,
			key_change_requested='', recovery_salt=NULL, recovery_wrapped_master_key=NULL, recovery_public_key=NULL, public_key=NULL,
			wrapped_private_key=NULL WHERE id=?`, id)
		return err
	})
}

// RequestKeyChange asks the user's devices to change the encryption
// passphrase ("passphrase"), also re-encrypting every file ("reencrypt"), or
// cancels the request (""). A signed-in device does the change: the server
// never sees keys.
func (s *Store) RequestKeyChange(ctx context.Context, id int64, mode string) error {
	switch mode {
	case "", "passphrase", "reencrypt":
	default:
		return errors.New("bad mode")
	}
	_, err := s.DB.ExecContext(ctx, `UPDATE users SET key_change_requested=? WHERE id=?`, mode, id)
	return err
}

func (s *Store) SetPassword(ctx context.Context, id int64, password string) error {
	h, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	_, err = s.DB.ExecContext(ctx, `UPDATE users SET password_hash=? WHERE id=?`, string(h), id)
	return err
}

// CheckPassword verifies a web UI login. Only enabled admins may log in.
func (s *Store) CheckPassword(ctx context.Context, username, password string) (*User, error) {
	u, err := s.GetUserByName(ctx, username)
	if err != nil {
		return nil, err
	}
	if u.Disabled || u.Role != "admin" || !u.passwordHash.Valid ||
		bcrypt.CompareHashAndPassword([]byte(u.passwordHash.String), []byte(password)) != nil {
		return nil, ErrNotFound
	}
	return u, nil
}

// EnsureAdmin creates the bootstrap admin from the environment if missing.
// An existing admin's password is left alone so it can be changed in the UI.
func (s *Store) EnsureAdmin(ctx context.Context, username, password string) error {
	if password == "" {
		return errors.New("ADMIN_PASSWORD is not set")
	}
	u, err := s.GetUserByName(ctx, username)
	if errors.Is(err, ErrNotFound) {
		u, err = s.CreateUser(ctx, username, "admin", 0)
		if err != nil {
			return err
		}
		return s.SetPassword(ctx, u.ID, password)
	}
	if err != nil {
		return err
	}
	if !u.passwordHash.Valid {
		return s.SetPassword(ctx, u.ID, password)
	}
	return nil
}

// ---- tokens ----

type Token struct {
	ID        int64
	UserID    int64
	Username  string
	Name      string
	Prefix    string
	CreatedAt time.Time
	LastUsed  sql.NullTime
	Revoked   bool
}

// CreateToken generates a login token. The plaintext is returned once and
// never stored.
func (s *Store) CreateToken(ctx context.Context, userID int64, name string) (string, error) {
	secret, hash := NewSecret("gcd_")
	_, err := s.DB.ExecContext(ctx, `INSERT INTO tokens(user_id, name, token_hash, prefix) VALUES (?,?,?,?)`,
		userID, name, hash, secret[:10])
	return secret, err
}

// ListTokens returns the tokens that are not revoked.
func (s *Store) ListTokens(ctx context.Context) ([]Token, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT t.id, t.user_id, u.username, t.name, t.prefix, t.created_at, t.last_used, t.revoked
		FROM tokens t JOIN users u ON u.id=t.user_id WHERE t.revoked=0 ORDER BY t.created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Token
	for rows.Next() {
		var t Token
		if err := rows.Scan(&t.ID, &t.UserID, &t.Username, &t.Name, &t.Prefix, &t.CreatedAt, &t.LastUsed, &t.Revoked); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Store) RevokeToken(ctx context.Context, id int64) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE tokens SET revoked=1 WHERE id=?`, id)
	return err
}

// AuthenticateToken checks a username + token pair for client login.
func (s *Store) AuthenticateToken(ctx context.Context, username, token string) (*User, error) {
	var tokenID int64
	err := s.DB.QueryRowContext(ctx, `SELECT t.id FROM tokens t JOIN users u ON u.id=t.user_id
		WHERE t.token_hash=? AND u.username=? AND t.revoked=0 AND u.disabled=0`, HashSecret(token), username).Scan(&tokenID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	s.DB.ExecContext(ctx, `UPDATE tokens SET last_used=NOW(3) WHERE id=?`, tokenID)
	return s.GetUserByName(ctx, username)
}

// CreatePairingCode makes a code that signs userID in once, until ttl ends.
func (s *Store) CreatePairingCode(ctx context.Context, userID int64, ttl time.Duration) (string, time.Time, error) {
	code, hash := NewSecret("gcp_")
	exp := time.Now().Add(ttl).UTC()
	s.DB.ExecContext(ctx, `DELETE FROM pairing_codes WHERE expires_at<NOW(3) OR used=1`)
	_, err := s.DB.ExecContext(ctx, `INSERT INTO pairing_codes(code_hash, user_id, expires_at) VALUES (?,?,?)`, hash, userID, exp)
	return code, exp, err
}

// AuthenticatePairingCode checks a username + pairing code and uses the code up.
func (s *Store) AuthenticatePairingCode(ctx context.Context, username, code string) (*User, error) {
	res, err := s.DB.ExecContext(ctx, `UPDATE pairing_codes p JOIN users u ON u.id=p.user_id SET p.used=1
		WHERE p.code_hash=? AND u.username=? AND p.used=0 AND p.expires_at>NOW(3) AND u.disabled=0`, HashSecret(code), username)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return nil, ErrNotFound
	}
	return s.GetUserByName(ctx, username)
}

// ---- devices ----

type Device struct {
	ID        int64
	UserID    int64
	Username  string
	Name      string
	OS        string
	CreatedAt time.Time
	LastSeen  sql.NullTime
	LastIP    sql.NullString
	LatencyMS sql.NullFloat64
	Revoked   bool
	Version   string // client build, "" before clients reported it
}

func (s *Store) CreateDevice(ctx context.Context, userID int64, name, os, ip, version string) (int64, error) {
	res, err := s.DB.ExecContext(ctx, `INSERT INTO devices(user_id, name, os, last_seen, last_ip, client_version) VALUES (?,?,?,NOW(3),?,?)`, userID, name, os, ip, version)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// LoginDevice returns the device a client signs in from: the user's device
// with the same key, updated, revoked no more and with its earlier sessions
// ended (a reinstalled app cannot end them itself), or else a new device. An
// empty key always makes a new device.
func (s *Store) LoginDevice(ctx context.Context, userID int64, key, name, os, ip, version string) (int64, error) {
	if key == "" {
		return s.CreateDevice(ctx, userID, name, os, ip, version)
	}
	var id int64
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `SELECT id FROM devices WHERE user_id=? AND device_key=? ORDER BY id DESC LIMIT 1 FOR UPDATE`, userID, key).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			res, err := tx.ExecContext(ctx, `INSERT INTO devices(user_id, device_key, name, os, last_seen, last_ip, client_version) VALUES (?,?,?,?,NOW(3),?,?)`,
				userID, key, name, os, ip, version)
			if err != nil {
				return err
			}
			id, err = res.LastInsertId()
			return err
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE devices SET name=?, os=?, last_seen=NOW(3), last_ip=?, client_version=?, revoked=0 WHERE id=?`,
			name, os, ip, version, id); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM sessions WHERE device_id=?`, id)
		return err
	})
	return id, err
}

// ListDevices returns the devices that are not revoked. Revoked ones stay in
// the database so transfer history keeps their names.
func (s *Store) ListDevices(ctx context.Context) ([]Device, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT d.id, d.user_id, u.username, d.name, d.os, d.created_at, d.last_seen, d.last_ip, d.latency_ms, d.revoked, d.client_version
		FROM devices d JOIN users u ON u.id=d.user_id WHERE d.revoked=0 ORDER BY d.last_seen DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Device
	for rows.Next() {
		var d Device
		if err := rows.Scan(&d.ID, &d.UserID, &d.Username, &d.Name, &d.OS, &d.CreatedAt, &d.LastSeen, &d.LastIP, &d.LatencyMS, &d.Revoked, &d.Version); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *Store) RevokeDevice(ctx context.Context, id int64) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE devices SET revoked=1 WHERE id=?`, id); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE device_id=?`, id)
		return err
	})
}

func (s *Store) TouchDevice(ctx context.Context, id int64, ip, version string) {
	s.DB.ExecContext(ctx, `UPDATE devices SET last_seen=NOW(3), last_ip=?, client_version=? WHERE id=?`, ip, version, id)
}

func (s *Store) SetDeviceLatency(ctx context.Context, id int64, ms float64) {
	s.DB.ExecContext(ctx, `UPDATE devices SET latency_ms=?, last_seen=NOW(3) WHERE id=?`, ms, id)
}

// ---- sessions ----

type Session struct {
	UserID   int64
	DeviceID int64 // 0 for admin web sessions
	CSRF     string
}

func (s *Store) CreateSession(ctx context.Context, userID, deviceID int64, ttl time.Duration) (token, csrf string, err error) {
	token, hash := NewSecret("gcs_")
	csrf, _ = NewSecret("")
	var dev any
	if deviceID != 0 {
		dev = deviceID
	}
	_, err = s.DB.ExecContext(ctx, `INSERT INTO sessions(token_hash, user_id, device_id, csrf, expires_at) VALUES (?,?,?,?,?)`,
		hash, userID, dev, csrf, time.Now().Add(ttl).UTC())
	return token, csrf, err
}

// LookupSession returns the session for token if it is valid and its user is
// enabled (and its device, if any, not revoked).
func (s *Store) LookupSession(ctx context.Context, token string) (*Session, error) {
	var ss Session
	var dev sql.NullInt64
	err := s.DB.QueryRowContext(ctx, `SELECT s.user_id, s.device_id, s.csrf FROM sessions s
		JOIN users u ON u.id=s.user_id LEFT JOIN devices d ON d.id=s.device_id
		WHERE s.token_hash=? AND s.expires_at>NOW(3) AND u.disabled=0 AND (d.id IS NULL OR d.revoked=0)`,
		HashSecret(token)).Scan(&ss.UserID, &dev, &ss.CSRF)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	ss.DeviceID = dev.Int64
	return &ss, err
}

func (s *Store) DeleteSession(ctx context.Context, token string) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash=?`, HashSecret(token))
	return err
}

func (s *Store) PurgeExpiredSessions(ctx context.Context) {
	s.DB.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at<NOW(3)`)
}
