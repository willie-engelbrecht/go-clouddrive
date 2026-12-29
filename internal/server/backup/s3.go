package backup

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"go-clouddrive/internal/server/db"
	"go-clouddrive/internal/server/storage"
	"go-clouddrive/internal/shared/gcrypto"
)

// S3 backs the server up to S3 storage: daily at a set time, or within
// minutes of every change. In the bucket, below the configured folder, it
// keeps:
//
//	key-check                          proves which backup key encrypted the folder
//	files/<volume id>/ab/cd/<blob id>  file contents, laid out as on the volume
//	snapshots/<time>/database.enc      the database at that time (gzipped SQL)
//	snapshots/<time>/files.enc         the files it needs, one key below files/ per line
//
// Everything is encrypted with the backup key (gcrypto stream format), on
// top of the clients' encryption of file contents. File contents never
// change, so each is uploaded once and shared by all snapshots. It is
// deleted when the last snapshot that needs it goes.
type S3 struct {
	Store   *db.Store
	Storage *storage.Storage
	// Notify tells clients that restored files arrived in a space, and
	// NotifyUser that a user has a new (restored) space.
	Notify     func(spaceID, seq int64)
	NotifyUser func(userID int64)
	// DefaultVolume holds restored files whose volume's folder is not usable.
	DefaultVolume string
	// DayOf groups snapshots into days, of which the newest each is kept.
	// Nil means the date in the server's time zone.
	DayOf func(time.Time) string

	run sync.Mutex // one backup or restore at a time

	mu         sync.Mutex // guards the fields below
	job        string     // "backup" or "restore" while one runs
	cancel     context.CancelFunc
	asked      bool // "Back up now"
	lastErr    string
	errTime    time.Time
	changedAt  time.Time // last change to any space
	dirtySince time.Time // first change since a backup started
	restoreMsg string
	restoreErr bool
	cache      *bucket       // the bucket as the last backup left it
	snap       *snapshotData // the database of the last snapshot read for a restore
	cacheTime  time.Time

	done, total atomic.Int64 // bytes of the running job
}

const (
	dbFile, listFile = "database.enc", "files.enc"
	keyCheckFile     = "key-check"
	keyCheckText     = "Go-CloudDrive backup key check"
	snapFormat       = "20060102-150405"
	s3Workers        = 4
	gb               = 1e9 // storage providers count in 10^9 bytes

	quiet    = time.Minute      // continuous: back up after a minute without changes,
	maxDelay = 5 * time.Minute  // or at the latest 5 minutes after the first one
	retry    = 15 * time.Minute // after a failed backup
	relist   = time.Hour        // how long a listing of the bucket is trusted
)

// Only keys of these forms are ever deleted.
var (
	blobKey   = regexp.MustCompile(`^files/\d+/[0-9a-f]{2}/[0-9a-f]{2}/[0-9a-f]{32}$`)
	snapKey   = regexp.MustCompile(`^snapshots/(\d{8}-\d{6})/(?:database|files)\.enc$`)
	legacyKey = regexp.MustCompile(`^(?:volumes/\d+/[0-9a-f]{2}/[0-9a-f]{2}/[0-9a-f]{32}|snapshots/\d{8}-\d{6}/(?:db\.sql|files)\.gz)$`) // unencrypted, from the first version
)

// ErrOtherKey means the folder holds backups made with another backup key.
var ErrOtherKey = errors.New("this folder in the bucket holds backups made with a different backup key: enter that key, or use another folder")

// Snapshot describes one complete backup in the bucket.
type Snapshot struct {
	Name   string
	Time   time.Time
	Files  int
	Size   int64 // its files as stored in the bucket, without the database
	DBSize int64
	Took   time.Duration // how long the backup took, 0 = not known
}

// State is what a successful backup left in the bucket.
type State struct {
	Snapshots []Snapshot // newest first
	Stored    int64      // bytes in the bucket folder
	Uploaded  int64
	Missing   int // files the server could not read, so not backed up
	Took      time.Duration
}

// Status describes the backups for the admin page.
type Status struct {
	Job         string // "backup" or "restore" while one runs
	Done, Total int64
	Err         string // why the last backup failed
	ErrTime     time.Time
	RestoreMsg  string // how the last restore went
	RestoreErr  bool
}

func (s *S3) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	job := s.job
	if job == "" && s.asked {
		job = "backup"
	}
	return Status{Job: job, Done: s.done.Load(), Total: s.total.Load(), Err: s.lastErr, ErrTime: s.errTime,
		RestoreMsg: s.restoreMsg, RestoreErr: s.restoreErr}
}

// Ask makes Run start a backup right away.
func (s *S3) Ask() {
	s.mu.Lock()
	s.asked = true
	s.mu.Unlock()
}

// Changed records a change to the files, for continuous backups.
func (s *S3) Changed() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.changedAt = time.Now()
	if s.dirtySince.IsZero() {
		s.dirtySince = s.changedAt
	}
}

// Reset stops a running backup or restore and forgets the last error: the
// settings changed.
func (s *S3) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel != nil {
		s.cancel()
	}
	s.asked, s.lastErr, s.cache = false, "", nil
}

// Due reports whether a backup should start at now. changedAt and
// dirtySince are the last change, and the first since the last backup
// started (zero if none).
func Due(cfg *db.S3Backup, now, changedAt, dirtySince time.Time) bool {
	if cfg == nil || !cfg.Enabled {
		return false
	}
	if !cfg.LastOK.Valid {
		return true
	}
	if cfg.Schedule == "continuous" {
		if dirtySince.IsZero() || !changedAt.After(cfg.LastOK.Time) {
			return false
		}
		return now.Sub(changedAt) >= quiet || now.Sub(dirtySince) >= maxDelay
	}
	// Daily: the last time of day at or before now.
	y, m, d := now.Date()
	slot := time.Date(y, m, d, 0, cfg.DailyAt, 0, 0, now.Location())
	if slot.After(now) {
		slot = slot.AddDate(0, 0, -1)
	}
	return cfg.LastOK.Time.Before(slot)
}

// Run makes backups when they are due, until ctx ends.
func (s *S3) Run(ctx context.Context) {
	s.Changed() // changes just before a restart are not known otherwise
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for tick := 1; ; tick++ {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		s.mu.Lock()
		asked, busy := s.asked, s.job != ""
		failed := s.lastErr != "" && time.Since(s.errTime) < retry
		changedAt, dirtySince := s.changedAt, s.dirtySince
		s.mu.Unlock()
		if busy || (!asked && (failed || tick%15 != 0)) {
			continue // check the schedule every 30 seconds
		}
		cfg, err := s.Store.GetS3Backup(ctx)
		if err != nil {
			slog.Error("s3 backup", "err", err)
			continue
		}
		if cfg != nil && (asked || Due(cfg, time.Now(), changedAt, dirtySince)) {
			s.attempt(ctx, cfg, asked)
		} else if asked {
			s.Reset()
		}
	}
}

func (s *S3) attempt(ctx context.Context, cfg *db.S3Backup, asked bool) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	s.mu.Lock()
	if s.job != "" {
		s.mu.Unlock()
		return
	}
	s.job, s.cancel, s.asked, s.dirtySince = "backup", cancel, false, time.Time{}
	s.mu.Unlock()
	err := s.Backup(ctx, cfg, asked)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.job, s.cancel = "", nil
	if ctx.Err() != nil {
		return // stopped, not failed
	}
	s.lastErr = ""
	if err != nil {
		s.lastErr, s.errTime = err.Error(), time.Now()
		if s.dirtySince.IsZero() {
			s.dirtySince = s.changedAt // still to back up
		}
		slog.Error("s3 backup", "err", err)
	}
}

// object is the current version of a key below the folder.
type object struct {
	size    int64
	version string
}

// bucket is the configured folder of a bucket, with what is in it.
type bucket struct {
	c       *minio.Client
	name    string
	folder  string // ends with /
	key     []byte // encrypts everything
	id      string // the settings it was opened with
	objects map[string]object
	stale   []minio.ObjectInfo // replaced and hidden versions, which still take up space
	lists   map[string][]string
}

func open(cfg *db.S3Backup) (*bucket, error) {
	u, err := url.Parse(cfg.Endpoint)
	if err != nil {
		return nil, err
	}
	if _, ok := gcrypto.NormalizeBackupKey(cfg.BackupKey); !ok {
		return nil, errors.New("there is no valid backup key")
	}
	c, err := minio.New(u.Host, &minio.Options{
		Creds:  credentials.NewStaticV4(cfg.AccessKey, cfg.SecretKey, ""),
		Secure: u.Scheme == "https", Region: cfg.Region, MaxRetries: 5,
	})
	if err != nil {
		return nil, err
	}
	return &bucket{c: c, name: cfg.Bucket, folder: cfg.Folder + "/", key: gcrypto.BackupCipherKey(cfg.BackupKey),
		id:    strings.Join([]string{cfg.Endpoint, cfg.Region, cfg.Bucket, cfg.Folder, cfg.AccessKey, cfg.SecretKey, cfg.BackupKey}, "\x00"),
		lists: map[string][]string{}}, nil
}

// checkKey verifies that the folder's backups were made with b's key. A
// folder without backups is fine.
func (b *bucket) checkKey(ctx context.Context) error {
	o, err := b.c.GetObject(ctx, b.name, b.folder+keyCheckFile, minio.GetObjectOptions{})
	if err != nil {
		return err
	}
	defer o.Close()
	data, err := io.ReadAll(io.LimitReader(o, 1024))
	if minio.ToErrorResponse(err).Code == minio.NoSuchKey {
		return nil
	}
	if err != nil {
		return err
	}
	if text, err := gcrypto.Unwrap(b.key, data); err != nil || string(text) != keyCheckText {
		return ErrOtherKey
	}
	return nil
}

// Check verifies that the settings allow everything a backup does: writing,
// reading, listing and deleting, and that the backup key fits the folder.
func Check(ctx context.Context, cfg *db.S3Backup) error {
	b, err := open(cfg)
	if err != nil {
		return err
	}
	const key, text = "connection-test", "Go-CloudDrive"
	if _, err := b.c.PutObject(ctx, b.name, b.folder+key, strings.NewReader(text), int64(len(text)), minio.PutObjectOptions{}); err != nil {
		return fmt.Errorf("cannot write to the bucket: %w", explain(err))
	}
	o, err := b.c.GetObject(ctx, b.name, b.folder+key, minio.GetObjectOptions{})
	if err == nil {
		_, err = io.Copy(io.Discard, o)
		o.Close()
	}
	if err != nil {
		return fmt.Errorf("cannot read from the bucket: %w", explain(err))
	}
	if err := b.list(ctx, key); err != nil {
		return fmt.Errorf("cannot list the bucket: %w", explain(err))
	}
	old := []minio.ObjectInfo{{Key: b.folder + key, VersionID: b.objects[key].version}}
	for _, v := range b.stale {
		if v.Key == b.folder+key {
			old = append(old, v)
		}
	}
	if err := b.remove(ctx, old); err != nil {
		return fmt.Errorf("cannot delete from the bucket: %w", explain(err))
	}
	return explain(b.checkKey(ctx))
}

func explain(err error) error {
	switch minio.ToErrorResponse(err).Code {
	case "InvalidAccessKeyId", "SignatureDoesNotMatch":
		return fmt.Errorf("the key ID or secret key is wrong (on Backblaze use an application key, not the master key): %w", err)
	case "NoSuchBucket":
		return fmt.Errorf("there is no such bucket at this endpoint: %w", err)
	case "AccessDenied":
		return fmt.Errorf("the key may not do this; it needs read and write access to the bucket: %w", err)
	case "NoSuchKey":
		return fmt.Errorf("it is no longer in the bucket; a newer backup of the same day may have replaced the snapshot, so reload the page and choose again: %w", err)
	}
	return err
}

// put stores r, of size bytes, at key below the folder, as is.
func (b *bucket) put(ctx context.Context, key string, r io.Reader, size int64) error {
	info, err := b.c.PutObject(ctx, b.name, b.folder+key, r, size, minio.PutObjectOptions{ContentType: "application/octet-stream", NumThreads: 1})
	if err != nil {
		return err
	}
	if old, ok := b.objects[key]; ok && old.version != info.VersionID {
		b.stale = append(b.stale, minio.ObjectInfo{Key: b.folder + key, VersionID: old.version, Size: old.size})
	}
	b.objects[key] = object{size, info.VersionID}
	return nil
}

// retryWaits are the pauses before an upload is tried again after a
// passing failure (see transient).
var retryWaits = []time.Duration{2 * time.Second, 10 * time.Second, 30 * time.Second}

// transient reports whether an upload that failed with err may work if
// tried again: the storage had a passing fault, such as Backblaze B2's
// "internal incident" (500), or the connection failed.
func transient(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	e := minio.ToErrorResponse(err)
	if e.StatusCode == 0 {
		return true // no answer from the storage
	}
	return e.StatusCode >= 500 || e.StatusCode == http.StatusTooManyRequests || e.Code == "RequestTimeout" || e.Code == "SlowDown"
}

// putEnc stores the size bytes of r, from where it is now, at key,
// encrypted. The upload streams, so the S3 client cannot retry it itself:
// after a passing failure it starts again from r's position.
func (b *bucket) putEnc(ctx context.Context, key string, r io.ReadSeeker, size int64) error {
	start, err := r.Seek(0, io.SeekCurrent)
	if err != nil {
		return err
	}
	for i := 0; ; i++ {
		err = b.putEncOnce(ctx, key, r, size)
		if err == nil || i == len(retryWaits) || !transient(err) {
			return err
		}
		slog.Warn("s3 backup: upload failed, trying again", "key", key, "err", err, "in", retryWaits[i])
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(retryWaits[i]):
		}
		if _, err := r.Seek(start, io.SeekStart); err != nil {
			return err
		}
	}
}

func (b *bucket) putEncOnce(ctx context.Context, key string, r io.Reader, size int64) error {
	pr, pw := io.Pipe()
	go func() {
		w, err := gcrypto.NewEncryptWriter(pw, b.key)
		if err == nil {
			_, err = io.Copy(w, io.LimitReader(r, size))
		}
		if err == nil {
			err = w.Close()
		}
		pw.CloseWithError(err)
	}()
	err := b.put(ctx, key, pr, gcrypto.CipherSize(size))
	pr.CloseWithError(errors.New("upload ended"))
	return err
}

// getEnc returns the decrypted content at key. A damaged object fails while
// it is read (gcrypto.ErrCorrupt).
func (b *bucket) getEnc(ctx context.Context, key string) (io.ReadCloser, error) {
	o, err := b.c.GetObject(ctx, b.name, b.folder+key, minio.GetObjectOptions{})
	if err != nil {
		return nil, err
	}
	// GetObject asks nothing yet; without this a missing object would look
	// like corrupt data to the decrypter.
	if _, err := o.Stat(); err != nil {
		o.Close()
		return nil, err
	}
	r, err := gcrypto.NewDecryptReader(bufio.NewReaderSize(o, 1<<20), b.key)
	if err != nil {
		o.Close()
		return nil, err
	}
	return struct {
		io.Reader
		io.Closer
	}{r, o}, nil
}

// list reads what is below the folder (or below sub in it), with old
// versions where the storage keeps them (Backblaze always does unless told
// otherwise).
func (b *bucket) list(ctx context.Context, sub string) error {
	ctx, cancel := context.WithCancel(ctx) // ends the listing if we return early
	defer cancel()
	for _, versions := range []bool{true, false} {
		b.objects, b.stale = map[string]object{}, nil
		var err error
		for o := range b.c.ListObjects(ctx, b.name, minio.ListObjectsOptions{Prefix: b.folder + sub, Recursive: true, WithVersions: versions}) {
			if err = o.Err; err != nil {
				break
			}
			if versions && (!o.IsLatest || o.IsDeleteMarker) {
				b.stale = append(b.stale, o)
			} else {
				b.objects[strings.TrimPrefix(o.Key, b.folder)] = object{o.Size, o.VersionID}
			}
		}
		if err == nil {
			return ctx.Err()
		}
		if !versions || minio.ToErrorResponse(err).Code != minio.NotImplemented {
			return err
		}
	}
	return nil
}

func (b *bucket) stored() (n int64) {
	for _, o := range b.objects {
		n += o.size
	}
	for _, o := range b.stale {
		n += o.Size
	}
	return n
}

// remove deletes object versions for good.
func (b *bucket) remove(ctx context.Context, objs []minio.ObjectInfo) error {
	ch := make(chan minio.ObjectInfo)
	go func() {
		defer close(ch)
		for _, o := range objs {
			select {
			case ch <- o:
			case <-ctx.Done():
				return
			}
		}
	}()
	var err error
	for e := range b.c.RemoveObjects(ctx, b.name, ch, minio.RemoveObjectsOptions{}) {
		if err == nil {
			err = fmt.Errorf("delete %s: %w", e.ObjectName, e.Err)
		}
	}
	if err == nil {
		err = ctx.Err()
	}
	return err
}

// snapshots returns the names of the complete snapshots, newest first. The
// database is uploaded last, so it marks a snapshot as complete.
func (b *bucket) snapshots() []string {
	var out []string
	for k := range b.objects {
		if m := snapKey.FindStringSubmatch(k); m != nil && path.Base(k) == dbFile {
			out = append(out, m[1])
		}
	}
	slices.Sort(out)
	slices.Reverse(out)
	return out
}

// files returns the list of files a snapshot needs.
func (b *bucket) files(ctx context.Context, snap string) ([]string, error) {
	if l, ok := b.lists[snap]; ok {
		return l, nil
	}
	rc, err := b.getEnc(ctx, "snapshots/"+snap+"/"+listFile)
	if err != nil {
		return nil, fmt.Errorf("file list of snapshot %s: %w", snap, err)
	}
	defer rc.Close()
	zr, err := gzip.NewReader(rc)
	if err != nil {
		return nil, fmt.Errorf("file list of snapshot %s: %w", snap, err)
	}
	l := []string{}
	sc := bufio.NewScanner(zr)
	for sc.Scan() {
		l = append(l, "files/"+sc.Text())
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("file list of snapshot %s: %w", snap, err)
	}
	b.lists[snap] = l
	return l, nil
}

func (s *S3) dayOf(t time.Time) string {
	if s.DayOf != nil {
		return s.DayOf(t)
	}
	return t.Local().Format("2006-01-02")
}

// kept returns the snapshots to keep: the newest keep ones, and the newest
// of each of the newest keep days that have one.
func (s *S3) kept(b *bucket, keep int) []string {
	var out []string
	seen := map[string]bool{}
	for i, n := range b.snapshots() {
		t, _ := time.Parse(snapFormat, n)
		d := s.dayOf(t)
		newest := !seen[d] && len(seen) < keep
		seen[d] = true
		if i < keep || newest {
			out = append(out, n)
		}
	}
	return out
}

// prune keeps the snapshots kept returns, what they need and the files in
// need, and deletes the rest. If a file list cannot be read, it
// deletes nothing.
func (s *S3) prune(ctx context.Context, b *bucket, keep int, need map[string]bool) error {
	snaps := s.kept(b, keep)
	used := map[string]bool{}
	for _, n := range snaps {
		l, err := b.files(ctx, n)
		if err != nil {
			return err
		}
		for _, k := range l {
			used[k] = true
		}
	}
	var old []minio.ObjectInfo
	var gone []string
	for k, o := range b.objects {
		m := snapKey.FindStringSubmatch(k)
		if (m != nil && !slices.Contains(snaps, m[1])) || (blobKey.MatchString(k) && !used[k] && !need[k]) ||
			(len(snaps) > 0 && legacyKey.MatchString(k)) {
			old = append(old, minio.ObjectInfo{Key: b.folder + k, VersionID: o.version})
			gone = append(gone, k)
		}
	}
	// Snapshots go before files, so that one never lacks files if this is
	// cut off; and a snapshot's database before its list.
	rank := func(k string) int {
		switch {
		case strings.HasSuffix(k, "/"+dbFile):
			return 0
		case strings.HasSuffix(k, "/"+listFile):
			return 1
		}
		return 2
	}
	slices.SortFunc(old, func(x, y minio.ObjectInfo) int {
		if r := rank(x.Key) - rank(y.Key); r != 0 {
			return r
		}
		return strings.Compare(x.Key, y.Key)
	})
	var other []minio.ObjectInfo
	for _, v := range b.stale {
		if k := strings.TrimPrefix(v.Key, b.folder); blobKey.MatchString(k) || snapKey.MatchString(k) || legacyKey.MatchString(k) || k == keyCheckFile {
			old = append(old, v)
		} else {
			other = append(other, v)
		}
	}
	if err := b.remove(ctx, old); err != nil {
		return err
	}
	for _, k := range gone {
		delete(b.objects, k)
		if m := snapKey.FindStringSubmatch(k); m != nil {
			delete(b.lists, m[1])
		}
	}
	b.stale = other
	// Parts of large files whose upload was cut off take up space too.
	for u := range b.c.ListIncompleteUploads(ctx, b.name, b.folder, true) {
		if u.Err != nil {
			slog.Warn("s3 backup: list unfinished uploads", "err", u.Err)
			break
		}
		b.c.RemoveIncompleteUpload(ctx, b.name, u.Key)
	}
	return nil
}

// bucketFor returns the bucket of cfg, listed, from the last backup if that
// is recent: only this server changes the folder.
func (s *S3) bucketFor(ctx context.Context, cfg *db.S3Backup) (*bucket, error) {
	b, err := open(cfg)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	c := s.cache
	fresh := c != nil && c.id == b.id && time.Since(s.cacheTime) < relist
	s.cache = nil // until this backup succeeds
	s.mu.Unlock()
	if fresh {
		return c, nil
	}
	if err := b.checkKey(ctx); err != nil {
		return nil, explain(err)
	}
	if err := b.list(ctx, ""); err != nil {
		return nil, fmt.Errorf("list the bucket: %w", explain(err))
	}
	return b, nil
}

// blob is a stored file to back up.
type blob struct {
	key, path string
	size      int64
	sha       string
}

// Backup makes one snapshot and removes those beyond what cfg.Keep keeps. Unless
// forced, it refuses to replace backups that have files by those of a
// server without any: that server probably still needs a restore.
func (s *S3) Backup(ctx context.Context, cfg *db.S3Backup, force bool) error {
	s.run.Lock()
	defer s.run.Unlock()
	s.done.Store(0)
	s.total.Store(0)
	start := time.Now()
	// Files deleted from now on must stay until they are uploaded.
	defer s.Storage.PauseGC()()

	b, err := s.bucketFor(ctx, cfg)
	if err != nil {
		return err
	}
	dump, blobs, err := s.snapshotDB(ctx)
	if err != nil {
		return fmt.Errorf("dump the database: %w", err)
	}
	defer os.Remove(dump.Name())
	defer dump.Close()
	dfi, err := dump.Stat()
	if err != nil {
		return err
	}
	if snaps := b.snapshots(); !force && len(blobs) == 0 && len(snaps) > 0 {
		if l, err := b.files(ctx, snaps[0]); err != nil || len(l) > 0 {
			return errors.New("the bucket has backups with files, but this server has none: restore a snapshot first, or press Back up now to back up this empty server anyway")
		}
	}

	// Make room first, but always leave the complete snapshots.
	need := make(map[string]bool, len(blobs))
	for _, f := range blobs {
		need[f.key] = true
	}
	if err := s.prune(ctx, b, cfg.Keep, need); err != nil {
		return fmt.Errorf("remove old snapshots: %w", explain(err))
	}

	var todo []blob
	var size int64
	for _, f := range blobs {
		if o, ok := b.objects[f.key]; ok && o.size == gcrypto.CipherSize(f.size) {
			continue
		}
		todo = append(todo, f)
		size += gcrypto.CipherSize(f.size)
	}
	if have, add := b.stored(), size+gcrypto.CipherSize(dfi.Size()); cfg.LimitGB > 0 && float64(have+add) > cfg.LimitGB*gb {
		return fmt.Errorf("the backup would exceed the limit of %g GB: %.2f GB are stored and this snapshot adds %.2f GB. Raise the limit or keep fewer days",
			cfg.LimitGB, float64(have)/gb, float64(add)/gb)
	}
	if _, ok := b.objects[keyCheckFile]; !ok {
		check, err := gcrypto.Wrap(b.key, []byte(keyCheckText))
		if err != nil {
			return err
		}
		if err := b.put(ctx, keyCheckFile, bytes.NewReader(check), int64(len(check))); err != nil {
			return explain(err)
		}
	}
	s.total.Store(size + gcrypto.CipherSize(dfi.Size()))
	missing, err := s.upload(ctx, b, todo)
	if err != nil {
		return explain(err)
	}

	// The snapshot itself: the list of its files, then the database.
	var list bytes.Buffer
	zw := gzip.NewWriter(&list)
	files := []string{}
	for _, f := range blobs {
		if !missing[f.key] {
			files = append(files, f.key)
			fmt.Fprintln(zw, strings.TrimPrefix(f.key, "files/"))
		}
	}
	if err := zw.Close(); err != nil {
		return err
	}
	snap := start.UTC().Format(snapFormat)
	dir := "snapshots/" + snap + "/"
	if err := b.putEnc(ctx, dir+listFile, bytes.NewReader(list.Bytes()), int64(list.Len())); err != nil {
		return explain(err)
	}
	if err := b.putEnc(ctx, dir+dbFile, dump, dfi.Size()); err != nil {
		return explain(err)
	}
	s.done.Add(gcrypto.CipherSize(dfi.Size()))
	b.lists[snap] = files
	if err := s.prune(ctx, b, cfg.Keep, nil); err != nil {
		return fmt.Errorf("the snapshot was made, but old ones could not be removed: %w", explain(err))
	}

	st := State{Stored: b.stored(), Uploaded: s.total.Load(), Missing: len(missing), Took: time.Since(start).Round(time.Second)}
	// The bucket does not say how long a backup took: keep what the last
	// backups noted.
	took := map[string]time.Duration{snap: max(st.Took, time.Second)}
	var prev State
	if json.Unmarshal([]byte(cfg.State), &prev) == nil {
		for _, p := range prev.Snapshots {
			if _, ok := took[p.Name]; !ok {
				took[p.Name] = p.Took
			}
		}
	}
	for _, n := range b.snapshots() {
		t, _ := time.Parse(snapFormat, n)
		var fsize int64
		for _, k := range b.lists[n] {
			fsize += b.objects[k].size
		}
		st.Snapshots = append(st.Snapshots, Snapshot{Name: n, Time: t, Files: len(b.lists[n]), Size: fsize,
			DBSize: b.objects["snapshots/"+n+"/"+dbFile].size, Took: took[n]})
	}
	slog.Info("s3 backup made", "snapshot", snap, "files", len(files), "new", len(todo), "missing", len(missing), "uploaded", st.Uploaded, "stored", st.Stored, "dur", st.Took)
	js, err := json.Marshal(st)
	if err != nil {
		return err
	}
	if err := s.Store.FinishS3Backup(ctx, cfg, start, string(js)); err != nil {
		return err
	}
	s.mu.Lock()
	s.cache, s.cacheTime = b, start
	s.mu.Unlock()
	return nil
}

// snapshotDB dumps the database to a temporary file and returns the stored
// files it refers to, both as of the same moment.
func (s *S3) snapshotDB(ctx context.Context) (f *os.File, blobs []blob, err error) {
	tx, err := s.Store.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	f, err = os.CreateTemp("", "gocd-backup-*")
	if err != nil {
		return nil, nil, err
	}
	defer func() {
		if err != nil {
			f.Close()
			os.Remove(f.Name())
		}
	}()
	zw := gzip.NewWriter(f)
	bw := bufio.NewWriterSize(zw, 1<<20)
	if err = dump(ctx, tx, bw); err != nil {
		return nil, nil, err
	}
	if err = errors.Join(bw.Flush(), zw.Close()); err != nil {
		return nil, nil, err
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return nil, nil, err
	}
	err = eachBlob(ctx, tx, true, func(b blob) { blobs = append(blobs, b) })
	return f, blobs, err
}

// backedUp keeps the blobs of spaces whose owner has the cloud backup on,
// and those no file refers to (yet).
const backedUp = ` AND (
	NOT EXISTS (SELECT 1 FROM files f WHERE f.blob_id=b.id)
		AND NOT EXISTS (SELECT 1 FROM file_versions f WHERE f.blob_id=b.id)
	OR EXISTS (SELECT 1 FROM files f JOIN spaces sp ON sp.id=f.space_id JOIN users u ON u.id=sp.owner_user_id
		WHERE f.blob_id=b.id AND u.s3_backup)
	OR EXISTS (SELECT 1 FROM file_versions f JOIN spaces sp ON sp.id=f.space_id JOIN users u ON u.id=sp.owner_user_id
		WHERE f.blob_id=b.id AND u.s3_backup))`

// eachBlob calls fn with every blob that is in use, or with only those the
// cloud backup includes.
func eachBlob(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, onlyBackedUp bool, fn func(blob)) error {
	query := `SELECT b.id, b.volume_id, v.path, b.size, b.cipher_sha256
		FROM blobs b JOIN volumes v ON v.id=b.volume_id WHERE b.deleted_at IS NULL`
	if onlyBackedUp {
		query += backedUp
	}
	rows, err := q.QueryContext(ctx, query)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, volPath string
		var vol int64
		var b blob
		if err := rows.Scan(&id, &vol, &volPath, &b.size, &b.sha); err != nil {
			return err
		}
		b.key = blobKeyFor(vol, id)
		b.path = storage.BlobPath(volPath, id)
		fn(b)
	}
	return rows.Err()
}

func blobKeyFor(vol int64, id string) string {
	return fmt.Sprintf("files/%d/%s/%s/%s", vol, id[:2], id[2:4], id)
}

// check reads the file and compares it with its recorded size and hash, so
// that damaged data is reported rather than backed up.
func (f blob) check() error {
	r, err := os.Open(f.path)
	if err != nil {
		return err
	}
	defer r.Close()
	h := sha256.New()
	n, err := io.Copy(h, r)
	if err != nil {
		return err
	}
	if n != f.size || hex.EncodeToString(h.Sum(nil)) != f.sha {
		return errors.New("the file is damaged")
	}
	return nil
}

// upload sends files in parallel and stops at the first error. It skips and
// returns the keys of files that are missing or damaged on the server.
func (s *S3) upload(ctx context.Context, b *bucket, files []blob) (map[string]bool, error) {
	missing := map[string]bool{}
	var mu sync.Mutex // guards missing and b
	err := parallel(ctx, files, func(ctx context.Context, f blob) error {
		if err := f.check(); err != nil {
			slog.Error("s3 backup: cannot read a stored file", "path", f.path, "err", err)
			mu.Lock()
			missing[f.key] = true
			mu.Unlock()
			return nil
		}
		r, err := os.Open(f.path)
		if err != nil {
			return err
		}
		defer r.Close()
		// put records the object in b, so the upload goes to a copy first.
		one := *b
		one.objects = map[string]object{}
		if err := one.putEnc(ctx, f.key, r, f.size); err != nil {
			return fmt.Errorf("upload %s: %w", path.Base(f.key), err)
		}
		mu.Lock()
		b.objects[f.key] = one.objects[f.key]
		mu.Unlock()
		s.done.Add(gcrypto.CipherSize(f.size))
		return nil
	})
	return missing, err
}

// parallel runs fn for each item with s3Workers at a time, and stops at the
// first error.
func parallel[T any](ctx context.Context, items []T, fn func(context.Context, T) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	ch := make(chan T)
	var wg sync.WaitGroup
	for range s3Workers {
		wg.Go(func() {
			for it := range ch {
				if ctx.Err() != nil {
					continue
				}
				if err := fn(ctx, it); err != nil {
					cancel(err)
				}
			}
		})
	}
	for _, it := range items {
		if ctx.Err() != nil {
			break
		}
		ch <- it
	}
	close(ch)
	wg.Wait()
	return context.Cause(ctx)
}
