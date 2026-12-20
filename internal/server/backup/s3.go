package backup

import (
	"bufio"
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
)

// S3 makes a snapshot of the server in S3 storage once a day. In the bucket,
// below the configured folder, it keeps:
//
//	volumes/<volume id>/ab/cd/<blob id>   encrypted file contents, laid out as on the volume
//	snapshots/<time>/db.sql.gz            the database at that time
//	snapshots/<time>/files.gz             the files it needs, one key below volumes/ per line
//
// File contents never change, so each is uploaded once and shared by all
// snapshots. It is deleted when the last snapshot that needs it goes.
type S3 struct {
	Store   *db.Store
	Storage *storage.Storage

	run sync.Mutex // one backup at a time

	mu      sync.Mutex // guards the fields below
	cancel  context.CancelFunc
	asked   bool // "Back up now"
	lastErr string
	errTime time.Time

	done, total atomic.Int64 // bytes uploaded by the running backup
}

const (
	dbFile, listFile = "db.sql.gz", "files.gz"
	snapFormat       = "20060102-150405"
	s3Workers        = 4
	gb               = 1e9 // storage providers count in 10^9 bytes
)

// Only keys of these forms are ever deleted.
var (
	blobKey = regexp.MustCompile(`^volumes/\d+/[0-9a-f]{2}/[0-9a-f]{2}/[0-9a-f]{32}$`)
	snapKey = regexp.MustCompile(`^snapshots/(\d{8}-\d{6})/(?:db\.sql|files)\.gz$`)
)

// Snapshot describes one complete backup in the bucket.
type Snapshot struct {
	Name   string
	Time   time.Time
	Files  int
	DBSize int64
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
	Running     bool
	Done, Total int64
	Err         string // why the last attempt failed
	ErrTime     time.Time
}

func (s *S3) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	return Status{Running: s.cancel != nil || s.asked, Done: s.done.Load(), Total: s.total.Load(), Err: s.lastErr, ErrTime: s.errTime}
}

// Ask makes Run start a backup right away.
func (s *S3) Ask() {
	s.mu.Lock()
	s.asked = true
	s.mu.Unlock()
}

// Reset stops a running backup and forgets its error: the settings changed.
func (s *S3) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel != nil {
		s.cancel()
	}
	s.asked, s.lastErr = false, ""
}

// Run makes a backup a day after the last one started, until ctx ends. One
// that failed is tried again every hour.
func (s *S3) Run(ctx context.Context) {
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for tick := 1; ; tick++ {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		s.mu.Lock()
		asked := s.asked
		failed := s.lastErr != "" && time.Since(s.errTime) < time.Hour
		s.mu.Unlock()
		if !asked && (failed || tick%30 != 0) {
			continue // check the schedule once a minute
		}
		cfg, err := s.Store.GetS3Backup(ctx)
		if err != nil {
			slog.Error("s3 backup", "err", err)
			continue
		}
		due := cfg != nil && cfg.Enabled && (!cfg.LastOK.Valid || time.Since(cfg.LastOK.Time) >= 24*time.Hour)
		if cfg != nil && (asked || due) {
			s.attempt(ctx, cfg)
		} else if asked {
			s.Reset()
		}
	}
}

func (s *S3) attempt(ctx context.Context, cfg *db.S3Backup) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	s.mu.Lock()
	s.cancel, s.asked = cancel, false
	s.mu.Unlock()
	err := s.Backup(ctx, cfg)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cancel = nil
	if ctx.Err() != nil {
		return // stopped, not failed
	}
	s.lastErr = ""
	if err != nil {
		s.lastErr, s.errTime = err.Error(), time.Now()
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
	objects map[string]object
	stale   []minio.ObjectInfo // replaced and hidden versions, which still take up space
	lists   map[string][]string
}

func open(cfg *db.S3Backup) (*bucket, error) {
	u, err := url.Parse(cfg.Endpoint)
	if err != nil {
		return nil, err
	}
	c, err := minio.New(u.Host, &minio.Options{
		Creds:  credentials.NewStaticV4(cfg.AccessKey, cfg.SecretKey, ""),
		Secure: u.Scheme == "https", Region: cfg.Region, MaxRetries: 5,
	})
	if err != nil {
		return nil, err
	}
	return &bucket{c: c, name: cfg.Bucket, folder: cfg.Folder + "/", lists: map[string][]string{}}, nil
}

// Check verifies that the settings allow everything a backup does: writing,
// reading, listing and deleting.
func Check(ctx context.Context, cfg *db.S3Backup) error {
	b, err := open(cfg)
	if err != nil {
		return err
	}
	const key, text = "connection-test", "Go-CloudDrive"
	if err := b.put(ctx, key, strings.NewReader(text), int64(len(text))); err != nil {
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
	if err := b.list(ctx); err != nil {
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
	return nil
}

func explain(err error) error {
	switch minio.ToErrorResponse(err).Code {
	case "InvalidAccessKeyId", "SignatureDoesNotMatch":
		return fmt.Errorf("the key ID or secret key is wrong (on Backblaze use an application key, not the master key): %w", err)
	case "NoSuchBucket":
		return fmt.Errorf("there is no such bucket at this endpoint: %w", err)
	case "AccessDenied":
		return fmt.Errorf("the key may not do this; it needs read and write access to the bucket: %w", err)
	}
	return err
}

func (b *bucket) put(ctx context.Context, key string, r io.Reader, size int64) error {
	_, err := b.c.PutObject(ctx, b.name, b.folder+key, r, size, minio.PutObjectOptions{ContentType: "application/octet-stream", NumThreads: 1})
	return err
}

// list reads the folder, with old versions where the storage keeps them
// (Backblaze always does unless told otherwise).
func (b *bucket) list(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx) // ends the listing if we return early
	defer cancel()
	for _, versions := range []bool{true, false} {
		b.objects, b.stale = map[string]object{}, nil
		var err error
		for o := range b.c.ListObjects(ctx, b.name, minio.ListObjectsOptions{Prefix: b.folder, Recursive: true, WithVersions: versions}) {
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

// snapshots returns the names of the complete snapshots, newest first.
// db.sql.gz is uploaded last, so it marks a snapshot as complete.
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
	o, err := b.c.GetObject(ctx, b.name, b.folder+"snapshots/"+snap+"/"+listFile, minio.GetObjectOptions{})
	if err != nil {
		return nil, err
	}
	defer o.Close()
	zr, err := gzip.NewReader(o)
	if err != nil {
		return nil, fmt.Errorf("file list of snapshot %s: %w", snap, err)
	}
	l := []string{}
	sc := bufio.NewScanner(zr)
	for sc.Scan() {
		l = append(l, "volumes/"+sc.Text())
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("file list of snapshot %s: %w", snap, err)
	}
	b.lists[snap] = l
	return l, nil
}

// prune keeps the newest keep snapshots, what they need and the files in
// need, and deletes the rest. If a file list cannot be read, it deletes
// nothing.
func (b *bucket) prune(ctx context.Context, keep int, need map[string]bool) error {
	snaps := b.snapshots()
	snaps = snaps[:min(keep, len(snaps))]
	used := map[string]bool{}
	for _, s := range snaps {
		l, err := b.files(ctx, s)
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
		if (m != nil && !slices.Contains(snaps, m[1])) || (blobKey.MatchString(k) && !used[k] && !need[k]) {
			old = append(old, minio.ObjectInfo{Key: b.folder + k, VersionID: o.version})
			gone = append(gone, k)
		}
	}
	// Snapshots go before files, so that one never lacks files if this is cut off.
	slices.SortFunc(old, func(x, y minio.ObjectInfo) int { return strings.Compare(x.Key, y.Key) })
	var other []minio.ObjectInfo
	for _, v := range b.stale {
		if k := strings.TrimPrefix(v.Key, b.folder); blobKey.MatchString(k) || snapKey.MatchString(k) {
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

// blob is a stored file to back up.
type blob struct {
	key, path string
	size      int64
	sha       string
}

// Backup makes one snapshot and removes the oldest beyond cfg.Keep.
func (s *S3) Backup(ctx context.Context, cfg *db.S3Backup) error {
	s.run.Lock()
	defer s.run.Unlock()
	s.done.Store(0)
	s.total.Store(0)
	start := time.Now()
	// Files deleted from now on must stay until they are uploaded.
	defer s.Storage.PauseGC()()

	b, err := open(cfg)
	if err != nil {
		return err
	}
	if err := b.list(ctx); err != nil {
		return fmt.Errorf("list the bucket: %w", explain(err))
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

	// Make room first, but always leave a complete snapshot.
	need := make(map[string]bool, len(blobs))
	for _, f := range blobs {
		need[f.key] = true
	}
	if err := b.prune(ctx, max(cfg.Keep-1, 1), need); err != nil {
		return fmt.Errorf("remove old snapshots: %w", explain(err))
	}

	var todo []blob
	var size int64
	for _, f := range blobs {
		if o, ok := b.objects[f.key]; ok && o.size == f.size {
			continue
		}
		todo = append(todo, f)
		size += f.size
	}
	if have, add := b.stored(), size+dfi.Size(); cfg.LimitGB > 0 && float64(have+add) > cfg.LimitGB*gb {
		return fmt.Errorf("the backup would exceed the limit of %g GB: %.2f GB are stored and this snapshot adds %.2f GB. Raise the limit or keep fewer snapshots",
			cfg.LimitGB, float64(have)/gb, float64(add)/gb)
	}
	s.total.Store(size + dfi.Size())
	missing, err := s.upload(ctx, b, todo)
	if err != nil {
		return explain(err)
	}

	// The snapshot itself: the list of its files, then the database.
	var list strings.Builder
	zw := gzip.NewWriter(&list)
	files := []string{}
	for _, f := range blobs {
		if !missing[f.key] {
			files = append(files, f.key)
			fmt.Fprintln(zw, strings.TrimPrefix(f.key, "volumes/"))
		}
	}
	if err := zw.Close(); err != nil {
		return err
	}
	snap := start.UTC().Format(snapFormat)
	dir := "snapshots/" + snap + "/"
	if err := b.put(ctx, dir+listFile, strings.NewReader(list.String()), int64(list.Len())); err != nil {
		return explain(err)
	}
	if err := b.put(ctx, dir+dbFile, dump, dfi.Size()); err != nil {
		return explain(err)
	}
	s.done.Add(dfi.Size())

	// List again: it gives the versions just written, and shows what is
	// really there.
	if err := b.list(ctx); err != nil {
		return explain(err)
	}
	for _, k := range append(files, dir+listFile, dir+dbFile) {
		if _, ok := b.objects[k]; !ok {
			return fmt.Errorf("%s is missing from the bucket after the upload", k)
		}
	}
	b.lists[snap] = files
	if err := b.prune(ctx, cfg.Keep, nil); err != nil {
		return fmt.Errorf("the snapshot was made, but old ones could not be removed: %w", explain(err))
	}

	st := State{Stored: b.stored(), Uploaded: size + dfi.Size() + int64(list.Len()), Missing: len(missing), Took: time.Since(start).Round(time.Second)}
	for _, n := range b.snapshots() {
		t, _ := time.Parse(snapFormat, n)
		st.Snapshots = append(st.Snapshots, Snapshot{Name: n, Time: t, Files: len(b.lists[n]), DBSize: b.objects["snapshots/"+n+"/"+dbFile].size})
	}
	slog.Info("s3 backup made", "snapshot", snap, "files", len(files), "new", len(todo), "missing", len(missing), "uploaded", st.Uploaded, "stored", st.Stored, "dur", st.Took)
	js, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return s.Store.FinishS3Backup(ctx, cfg, start, string(js))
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
	rows, err := tx.QueryContext(ctx, `SELECT b.id, b.volume_id, v.path, b.size, b.cipher_sha256
		FROM blobs b JOIN volumes v ON v.id=b.volume_id WHERE b.deleted_at IS NULL`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, volPath string
		var vol int64
		var b blob
		if err = rows.Scan(&id, &vol, &volPath, &b.size, &b.sha); err != nil {
			return nil, nil, err
		}
		b.key = fmt.Sprintf("volumes/%d/%s/%s/%s", vol, id[:2], id[2:4], id)
		b.path = storage.BlobPath(volPath, id)
		blobs = append(blobs, b)
	}
	err = rows.Err()
	return f, blobs, err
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
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	ch := make(chan blob)
	missing := map[string]bool{}
	var mu sync.Mutex // guards missing
	var wg sync.WaitGroup
	for range s3Workers {
		wg.Go(func() {
			for f := range ch {
				if ctx.Err() != nil {
					continue
				}
				if err := f.check(); err != nil {
					slog.Error("s3 backup: cannot read a stored file", "path", f.path, "err", err)
					mu.Lock()
					missing[f.key] = true
					mu.Unlock()
				} else if err := s.uploadOne(ctx, b, f); err != nil {
					cancel(fmt.Errorf("upload %s: %w", path.Base(f.key), err))
				}
			}
		})
	}
	for _, f := range files {
		if ctx.Err() != nil {
			break
		}
		ch <- f
	}
	close(ch)
	wg.Wait()
	return missing, context.Cause(ctx)
}

func (s *S3) uploadOne(ctx context.Context, b *bucket, f blob) error {
	r, err := os.Open(f.path)
	if err != nil {
		return err
	}
	defer r.Close()
	if err := b.put(ctx, f.key, r, f.size); err != nil {
		return err
	}
	s.done.Add(f.size)
	return nil
}
