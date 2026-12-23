package db

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

type Volume struct {
	ID            int64
	Name          string
	Path          string
	CapacityBytes int64
	Status        string // active | readonly | disabled
	CreatedAt     time.Time
	UsedBytes     int64
	BlobCount     int64
}

func (s *Store) ListVolumes(ctx context.Context) ([]Volume, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT v.id, v.name, v.path, v.capacity_bytes, v.status, v.created_at,
		COALESCE(SUM(b.size),0), COUNT(b.id)
		FROM volumes v LEFT JOIN blobs b ON b.volume_id=v.id GROUP BY v.id ORDER BY v.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Volume
	for rows.Next() {
		var v Volume
		if err := rows.Scan(&v.ID, &v.Name, &v.Path, &v.CapacityBytes, &v.Status, &v.CreatedAt, &v.UsedBytes, &v.BlobCount); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s *Store) GetVolume(ctx context.Context, id int64) (*Volume, error) {
	var v Volume
	err := s.DB.QueryRowContext(ctx, `SELECT id, name, path, capacity_bytes, status, created_at FROM volumes WHERE id=?`, id).
		Scan(&v.ID, &v.Name, &v.Path, &v.CapacityBytes, &v.Status, &v.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &v, err
}

func (s *Store) CreateVolume(ctx context.Context, name, path string, capacity int64) error {
	_, err := s.DB.ExecContext(ctx, `INSERT INTO volumes(name, path, capacity_bytes) VALUES (?,?,?)`, name, path, capacity)
	if isDuplicate(err) {
		return ErrExists
	}
	return err
}

func (s *Store) UpdateVolume(ctx context.Context, id int64, status string, capacity int64) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE volumes SET status=?, capacity_bytes=? WHERE id=?`, status, capacity, id)
	return err
}

// DeleteVolume removes an empty volume record.
func (s *Store) DeleteVolume(ctx context.Context, id int64) error {
	var n int
	if err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM blobs WHERE volume_id=?`, id).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return ErrConflict
	}
	_, err := s.DB.ExecContext(ctx, `DELETE FROM volumes WHERE id=?`, id)
	return err
}

// DeadBlob is a blob no file references any more.
type DeadBlob struct {
	ID   string
	Path string // volume path
}

// DeadBlobs returns blobs marked deleted before the cutoff.
func (s *Store) DeadBlobs(ctx context.Context, before time.Time, limit int) ([]DeadBlob, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT b.id, v.path FROM blobs b JOIN volumes v ON v.id=b.volume_id
		WHERE b.deleted_at IS NOT NULL AND b.deleted_at<? LIMIT ?`, before.UTC(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DeadBlob
	for rows.Next() {
		var d DeadBlob
		if err := rows.Scan(&d.ID, &d.Path); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *Store) ForgetBlob(ctx context.Context, id string) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM blobs WHERE id=? AND deleted_at IS NOT NULL`, id)
	return err
}

// BlobIDs returns the ids of all blobs the database keeps on a volume.
func (s *Store) BlobIDs(ctx context.Context, volumeID int64) (map[string]bool, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id FROM blobs WHERE volume_id=?`, volumeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids[id] = true
	}
	return ids, rows.Err()
}

// BlobLocation returns the volume path holding a blob.
func (s *Store) BlobLocation(ctx context.Context, blobID string) (string, error) {
	var p string
	err := s.DB.QueryRowContext(ctx, `SELECT v.path FROM blobs b JOIN volumes v ON v.id=b.volume_id WHERE b.id=?`, blobID).Scan(&p)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return p, err
}

// ---- transfers and metrics ----

type Transfer struct {
	TS         time.Time
	UserID     int64
	Username   string
	DeviceID   sql.NullInt64
	DeviceName sql.NullString
	Direction  string
	Path       string
	Bytes      int64         // as sent: compressed and encrypted
	PlainBytes sql.NullInt64 // before compression (and encryption), when known
	DurationMS int64
	OK         bool
	Error      string
}

func (s *Store) RecordTransfer(ctx context.Context, t Transfer) {
	var dev any
	if t.DeviceID.Valid {
		dev = t.DeviceID.Int64
	}
	if len(t.Error) > 255 {
		t.Error = t.Error[:255]
	}
	s.DB.ExecContext(ctx, `INSERT INTO transfers(user_id, device_id, direction, path, bytes, plain_bytes, duration_ms, ok, error)
		VALUES (?,?,?,?,?,?,?,?,?)`, t.UserID, dev, t.Direction, t.Path, t.Bytes, t.PlainBytes, t.DurationMS, t.OK, t.Error)
}

// ListTransfers returns the latest transfers, newest first; with search, only
// those whose path contains it (ignoring case).
func (s *Store) ListTransfers(ctx context.Context, limit int, search string) ([]Transfer, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT t.ts, t.user_id, COALESCE(u.username,'?'), t.device_id, d.name, t.direction, t.path,
		t.bytes, t.plain_bytes, t.duration_ms, t.ok, t.error
		FROM transfers t LEFT JOIN users u ON u.id=t.user_id LEFT JOIN devices d ON d.id=t.device_id
		WHERE LOWER(t.path) LIKE LOWER(?) ORDER BY t.id DESC LIMIT ?`, "%"+likeEscape(search)+"%", limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Transfer
	for rows.Next() {
		var t Transfer
		if err := rows.Scan(&t.TS, &t.UserID, &t.Username, &t.DeviceID, &t.DeviceName, &t.Direction, &t.Path, &t.Bytes,
			&t.PlainBytes, &t.DurationMS, &t.OK, &t.Error); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

type MinuteMetrics struct {
	TS           time.Time `json:"ts"`
	BytesIn      int64     `json:"bytes_in"`
	BytesOut     int64     `json:"bytes_out"`
	Requests     int64     `json:"requests"`
	Uploads      int64     `json:"uploads"`
	Downloads    int64     `json:"downloads"`
	AvgLatencyMS *float64  `json:"avg_latency_ms"`
	FilesTotal   int64     `json:"files_total"`
	StoredBytes  int64     `json:"stored_bytes"`
	// The current files before compression and as stored.
	FilesPlainBytes  int64 `json:"files_plain_bytes"`
	FilesStoredBytes int64 `json:"files_stored_bytes"`
}

func (s *Store) InsertMetrics(ctx context.Context, m MinuteMetrics) error {
	_, err := s.DB.ExecContext(ctx, `INSERT INTO metrics_minute(ts, bytes_in, bytes_out, requests, uploads, downloads, avg_latency_ms, files_total, stored_bytes,
		files_plain_bytes, files_stored_bytes)
		VALUES (?,?,?,?,?,?,?,?,?,?,?) ON DUPLICATE KEY UPDATE bytes_in=bytes_in+VALUES(bytes_in), bytes_out=bytes_out+VALUES(bytes_out),
		requests=requests+VALUES(requests), uploads=uploads+VALUES(uploads), downloads=downloads+VALUES(downloads),
		avg_latency_ms=VALUES(avg_latency_ms), files_total=VALUES(files_total), stored_bytes=VALUES(stored_bytes),
		files_plain_bytes=VALUES(files_plain_bytes), files_stored_bytes=VALUES(files_stored_bytes)`,
		m.TS.UTC(), m.BytesIn, m.BytesOut, m.Requests, m.Uploads, m.Downloads, m.AvgLatencyMS, m.FilesTotal, m.StoredBytes,
		m.FilesPlainBytes, m.FilesStoredBytes)
	return err
}

// MetricsSince returns per-minute metrics after since, oldest first.
func (s *Store) MetricsSince(ctx context.Context, since time.Time) ([]MinuteMetrics, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT ts, bytes_in, bytes_out, requests, uploads, downloads, avg_latency_ms, files_total, stored_bytes,
		files_plain_bytes, files_stored_bytes FROM metrics_minute WHERE ts>=? ORDER BY ts`, since.UTC())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []MinuteMetrics{}
	for rows.Next() {
		var m MinuteMetrics
		var lat sql.NullFloat64
		if err := rows.Scan(&m.TS, &m.BytesIn, &m.BytesOut, &m.Requests, &m.Uploads, &m.Downloads, &lat, &m.FilesTotal, &m.StoredBytes,
			&m.FilesPlainBytes, &m.FilesStoredBytes); err != nil {
			return nil, err
		}
		if lat.Valid {
			m.AvgLatencyMS = &lat.Float64
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

type Totals struct {
	Users, Devices, Files, Dirs int64
	StoredPlain, StoredCipher   int64
	BytesIn, BytesOut           int64
	Uploads, Downloads          int64
	// The current files as stored (compressed and encrypted; StoredPlain is
	// their size before), and how many of them are not compressed yet
	// because they were uploaded before compression.
	FilesStored, FilesUnchecked int64
}

func (s *Store) Totals(ctx context.Context) (*Totals, error) {
	t := &Totals{}
	err := s.DB.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM users),
		(SELECT COUNT(*) FROM devices WHERE revoked=0),
		(SELECT COUNT(*) FROM files WHERE deleted=0 AND is_dir=0),
		(SELECT COUNT(*) FROM files WHERE deleted=0 AND is_dir=1),
		(SELECT COALESCE(SUM(size),0) FROM files WHERE deleted=0),
		(SELECT COALESCE(SUM(size),0) FROM blobs WHERE deleted_at IS NULL),
		(SELECT COALESCE(SUM(bytes_in),0) FROM metrics_minute),
		(SELECT COALESCE(SUM(bytes_out),0) FROM metrics_minute),
		(SELECT COALESCE(SUM(uploads),0) FROM metrics_minute),
		(SELECT COALESCE(SUM(downloads),0) FROM metrics_minute),
		(SELECT COALESCE(SUM(cipher_size),0) FROM files WHERE deleted=0 AND is_dir=0),
		(SELECT COUNT(*) FROM files WHERE deleted=0 AND is_dir=0 AND compression=0)`).
		Scan(&t.Users, &t.Devices, &t.Files, &t.Dirs, &t.StoredPlain, &t.StoredCipher, &t.BytesIn, &t.BytesOut, &t.Uploads, &t.Downloads,
			&t.FilesStored, &t.FilesUnchecked)
	return t, err
}

// AvgDeviceLatency is the mean latency of devices seen in the last 5 minutes.
func (s *Store) AvgDeviceLatency(ctx context.Context) *float64 {
	var v sql.NullFloat64
	s.DB.QueryRowContext(ctx, `SELECT AVG(latency_ms) FROM devices WHERE revoked=0 AND latency_ms IS NOT NULL AND last_seen > NOW(3) - INTERVAL 5 MINUTE`).Scan(&v)
	if !v.Valid {
		return nil
	}
	return &v.Float64
}

// DeviceMinute is one metrics interval of traffic of one device. Requests and
// StoredBytes are not tracked per device.
type DeviceMinute struct {
	DeviceID int64
	MinuteMetrics
}

func (s *Store) InsertDeviceMetrics(ctx context.Context, rows []DeviceMinute) error {
	for _, m := range rows {
		_, err := s.DB.ExecContext(ctx, `INSERT INTO device_metrics_minute(ts, device_id, bytes_in, bytes_out, uploads, downloads, avg_latency_ms, files_total)
			VALUES (?,?,?,?,?,?,?,?) ON DUPLICATE KEY UPDATE bytes_in=bytes_in+VALUES(bytes_in), bytes_out=bytes_out+VALUES(bytes_out),
			uploads=uploads+VALUES(uploads), downloads=downloads+VALUES(downloads),
			avg_latency_ms=VALUES(avg_latency_ms), files_total=VALUES(files_total)`,
			m.TS.UTC(), m.DeviceID, m.BytesIn, m.BytesOut, m.Uploads, m.Downloads, m.AvgLatencyMS, m.FilesTotal)
		if err != nil {
			return err
		}
	}
	return nil
}

// DeviceMetricsSince returns a device's per-minute metrics after since, oldest first.
func (s *Store) DeviceMetricsSince(ctx context.Context, deviceID int64, since time.Time) ([]MinuteMetrics, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT ts, bytes_in, bytes_out, uploads, downloads, avg_latency_ms, files_total
		FROM device_metrics_minute WHERE device_id=? AND ts>=? ORDER BY ts`, deviceID, since.UTC())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []MinuteMetrics{}
	for rows.Next() {
		var m MinuteMetrics
		var lat sql.NullFloat64
		if err := rows.Scan(&m.TS, &m.BytesIn, &m.BytesOut, &m.Uploads, &m.Downloads, &lat, &m.FilesTotal); err != nil {
			return nil, err
		}
		if lat.Valid {
			m.AvgLatencyMS = &lat.Float64
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// userFiles selects the files of the spaces the device's user is a member of.
const userFiles = `FROM files f JOIN space_members m ON m.space_id=f.space_id
	JOIN devices d ON d.user_id=m.user_id WHERE d.id=? AND f.deleted=0`

// DeviceFileCounts returns the number of files the user of each device has.
func (s *Store) DeviceFileCounts(ctx context.Context, ids []int64) (map[int64]int64, error) {
	out := map[int64]int64{}
	for _, id := range ids {
		var n int64
		if err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) `+userFiles+` AND f.is_dir=0`, id).Scan(&n); err != nil {
			return out, err
		}
		out[id] = n
	}
	return out, nil
}

// DeviceTotals is Totals for one device: the files of its user, and the
// traffic of the device itself.
func (s *Store) DeviceTotals(ctx context.Context, deviceID int64) (*Totals, error) {
	t := &Totals{Users: 1, Devices: 1}
	err := s.DB.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) `+userFiles+` AND f.is_dir=0),
		(SELECT COUNT(*) `+userFiles+` AND f.is_dir=1),
		(SELECT COALESCE(SUM(f.size),0) `+userFiles+`),
		(SELECT COALESCE(SUM(f.cipher_size),0) `+userFiles+`),
		(SELECT COALESCE(SUM(bytes_in),0) FROM device_metrics_minute WHERE device_id=?),
		(SELECT COALESCE(SUM(bytes_out),0) FROM device_metrics_minute WHERE device_id=?),
		(SELECT COALESCE(SUM(uploads),0) FROM device_metrics_minute WHERE device_id=?),
		(SELECT COALESCE(SUM(downloads),0) FROM device_metrics_minute WHERE device_id=?),
		(SELECT COUNT(*) `+userFiles+` AND f.is_dir=0 AND f.compression=0)`,
		deviceID, deviceID, deviceID, deviceID, deviceID, deviceID, deviceID, deviceID, deviceID).
		Scan(&t.Files, &t.Dirs, &t.StoredPlain, &t.StoredCipher, &t.BytesIn, &t.BytesOut, &t.Uploads, &t.Downloads, &t.FilesUnchecked)
	t.FilesStored = t.StoredCipher // the user's current files
	return t, err
}

// RangeTotals is the traffic since a time, of the whole server or of one
// device (deviceID 0 means the whole server), with the files and stored bytes at the first metrics
// interval at or after that time: nil without one. Stored bytes are not
// tracked per device.
type RangeTotals struct {
	BytesIn, BytesOut     int64
	Uploads, Downloads    int64
	FilesThen, StoredThen *int64
}

func (s *Store) RangeTotals(ctx context.Context, deviceID int64, since time.Time) (*RangeTotals, error) {
	t := &RangeTotals{}
	var files, stored int64
	var err error
	if deviceID == 0 {
		err = s.DB.QueryRowContext(ctx, `SELECT COALESCE(SUM(bytes_in),0), COALESCE(SUM(bytes_out),0),
			COALESCE(SUM(uploads),0), COALESCE(SUM(downloads),0) FROM metrics_minute WHERE ts>=?`, since.UTC()).
			Scan(&t.BytesIn, &t.BytesOut, &t.Uploads, &t.Downloads)
		if err == nil {
			err = s.DB.QueryRowContext(ctx, `SELECT files_total, stored_bytes FROM metrics_minute
				WHERE ts>=? ORDER BY ts LIMIT 1`, since.UTC()).Scan(&files, &stored)
			t.FilesThen, t.StoredThen = &files, &stored
		}
	} else {
		err = s.DB.QueryRowContext(ctx, `SELECT COALESCE(SUM(bytes_in),0), COALESCE(SUM(bytes_out),0),
			COALESCE(SUM(uploads),0), COALESCE(SUM(downloads),0) FROM device_metrics_minute WHERE device_id=? AND ts>=?`,
			deviceID, since.UTC()).Scan(&t.BytesIn, &t.BytesOut, &t.Uploads, &t.Downloads)
		if err == nil {
			err = s.DB.QueryRowContext(ctx, `SELECT files_total FROM device_metrics_minute
				WHERE device_id=? AND ts>=? ORDER BY ts LIMIT 1`, deviceID, since.UTC()).Scan(&files)
			t.FilesThen = &files
		}
	}
	if errors.Is(err, sql.ErrNoRows) {
		t.FilesThen, t.StoredThen = nil, nil
		err = nil
	}
	if err != nil {
		return nil, err
	}
	return t, nil
}

// DeviceLatency is a device's last measured latency, if it was seen in the last 5 minutes.
func (s *Store) DeviceLatency(ctx context.Context, deviceID int64) *float64 {
	var v sql.NullFloat64
	s.DB.QueryRowContext(ctx, `SELECT latency_ms FROM devices WHERE id=? AND last_seen > NOW(3) - INTERVAL 5 MINUTE`, deviceID).Scan(&v)
	if !v.Valid {
		return nil
	}
	return &v.Float64
}

// MetricsRetention is how long metrics rows are kept.
const MetricsRetention = 30 * 24 * time.Hour

// metricsArchiveTS is the row that keeps the sums of purged metrics, so the
// all-time totals on the dashboard stay right. Charts never read that far back.
var metricsArchiveTS = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)

// PurgeMetrics adds the metrics rows older than before to the archive row
// (per device for device metrics) and deletes them.
func (s *Store) PurgeMetrics(ctx context.Context, before time.Time) error {
	a, b := metricsArchiveTS, before.UTC()
	return s.inTx(ctx, func(tx *sql.Tx) error {
		for _, q := range []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO metrics_minute(ts, bytes_in, bytes_out, requests, uploads, downloads)
				SELECT ?, COALESCE(SUM(bytes_in),0), COALESCE(SUM(bytes_out),0), COALESCE(SUM(requests),0),
					COALESCE(SUM(uploads),0), COALESCE(SUM(downloads),0)
				FROM metrics_minute WHERE ts > ? AND ts < ?
				ON DUPLICATE KEY UPDATE bytes_in=bytes_in+VALUES(bytes_in), bytes_out=bytes_out+VALUES(bytes_out),
					requests=requests+VALUES(requests), uploads=uploads+VALUES(uploads), downloads=downloads+VALUES(downloads)`,
				[]any{a, a, b}},
			{`DELETE FROM metrics_minute WHERE ts > ? AND ts < ?`, []any{a, b}},
			{`INSERT INTO device_metrics_minute(ts, device_id, bytes_in, bytes_out, uploads, downloads)
				SELECT ?, device_id, SUM(bytes_in), SUM(bytes_out), SUM(uploads), SUM(downloads)
				FROM device_metrics_minute WHERE ts > ? AND ts < ? GROUP BY device_id
				ON DUPLICATE KEY UPDATE bytes_in=bytes_in+VALUES(bytes_in), bytes_out=bytes_out+VALUES(bytes_out),
					uploads=uploads+VALUES(uploads), downloads=downloads+VALUES(downloads)`,
				[]any{a, a, b}},
			{`DELETE FROM device_metrics_minute WHERE ts > ? AND ts < ?`, []any{a, b}},
		} {
			if _, err := tx.ExecContext(ctx, q.sql, q.args...); err != nil {
				return err
			}
		}
		return nil
	})
}
