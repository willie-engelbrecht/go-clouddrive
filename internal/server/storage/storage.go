// Package storage keeps encrypted blobs on the server's volumes.
//
// A blob lives at <volume>/<id[0:2]>/<id[2:4]>/<id>. Uploads are written to
// <volume>/tmp first and only renamed into place after the hash was checked.
package storage

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"go-clouddrive/internal/server/db"
)

var (
	ErrNoVolume     = errors.New("no active volume has enough free space")
	ErrHashMismatch = errors.New("content hash mismatch")
)

type Storage struct {
	db *db.Store
	gc sync.Mutex // held while blobs are removed, or must not be

	mu       sync.Mutex
	vols     []db.Volume // cached for PickVolume
	volsTime time.Time
}

// volumeCacheTTL bounds how long volume changes made in the admin UI take
// to apply to new uploads.
const volumeCacheTTL = 10 * time.Second

func New(store *db.Store) *Storage { return &Storage{db: store} }

// EnsureDefaultVolume creates a volume at path if no volume exists yet.
func (s *Storage) EnsureDefaultVolume(ctx context.Context, path string) error {
	vols, err := s.db.ListVolumes(ctx)
	if err != nil {
		return err
	}
	if len(vols) > 0 {
		return nil
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	if err := PrepareVolume(abs); err != nil {
		return err
	}
	slog.Info("created default volume", "path", abs)
	return s.db.CreateVolume(ctx, "Default Volume", abs, 0)
}

// PrepareVolume creates the volume directory and checks it is writable.
func PrepareVolume(path string) error {
	if err := os.MkdirAll(filepath.Join(path, "tmp"), 0o750); err != nil {
		return fmt.Errorf("volume %s: %w", path, err)
	}
	f, err := os.CreateTemp(filepath.Join(path, "tmp"), "probe-*")
	if err != nil {
		return fmt.Errorf("volume %s is not writable: %w", path, err)
	}
	f.Close()
	return os.Remove(f.Name())
}

// CheckVolume reports a problem if the volume directory is not usable.
func CheckVolume(path string) error {
	st, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !st.IsDir() {
		return fmt.Errorf("%s is not a directory", path)
	}
	return nil
}

// VolumeFree returns the free bytes of a volume: the smaller of disk free
// space and remaining configured capacity. -1 means unknown.
func VolumeFree(v db.Volume) int64 {
	free, err := diskFree(v.Path)
	if err != nil {
		free = -1
	}
	if v.CapacityBytes > 0 {
		left := max(v.CapacityBytes-v.UsedBytes, 0)
		if free < 0 || left < free {
			free = left
		}
	}
	return free
}

// PickVolume chooses the active volume with the most free space that can
// hold size more bytes. The volume list is cached briefly: computing usage
// sums over all blobs.
func (s *Storage) PickVolume(ctx context.Context, size int64) (*db.Volume, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.vols == nil || time.Since(s.volsTime) > volumeCacheTTL {
		vols, err := s.db.ListVolumes(ctx)
		if err != nil {
			return nil, err
		}
		s.vols, s.volsTime = vols, time.Now()
	}
	var best *db.Volume
	var bestFree int64 = -2
	for i := range s.vols {
		v := &s.vols[i]
		if v.Status != "active" {
			continue
		}
		free := VolumeFree(*v)
		if free >= 0 && free < size {
			continue
		}
		if free == -1 {
			free = 0 // unknown: usable, but prefer volumes with known space
		}
		if free > bestFree {
			best, bestFree = v, free
		}
	}
	if best == nil {
		return nil, ErrNoVolume
	}
	best.UsedBytes += size // keep the cached usage roughly current
	v := *best
	return &v, nil
}

func newBlobID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// PauseGC keeps the files of deleted blobs on disk until resume is called.
func (s *Storage) PauseGC() (resume func()) {
	s.gc.Lock()
	return s.gc.Unlock
}

// BlobPath is where a blob lives on the volume at volPath.
func BlobPath(volPath, id string) string {
	return filepath.Join(volPath, id[:2], id[2:4], id)
}

// Received is a blob stored on a volume but not yet committed to the DB.
type Received struct {
	ID     string
	Volume *db.Volume
	Size   int64
	SHA256 string
	path   string
}

// Discard removes a received blob that was not committed.
func (r *Received) Discard() { os.Remove(r.path) }

// Receive streams r into a new blob on vol. It fails with ErrHashMismatch if
// the SHA-256 of the data is not wantSHA, or the size is not wantSize.
func (s *Storage) Receive(vol *db.Volume, r io.Reader, wantSize int64, wantSHA string) (*Received, error) {
	id := newBlobID()
	if err := WriteBlob(vol.Path, id, r, wantSize, wantSHA); err != nil {
		return nil, err
	}
	return &Received{ID: id, Volume: vol, Size: wantSize, SHA256: wantSHA, path: BlobPath(vol.Path, id)}, nil
}

// WriteBlob stores the blob id on the volume at volPath, from r, if its
// size and SHA-256 are as given; else it fails with ErrHashMismatch.
func WriteBlob(volPath, id string, r io.Reader, wantSize int64, wantSHA string) error {
	if err := os.MkdirAll(filepath.Join(volPath, "tmp"), 0o750); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Join(volPath, "tmp"), id+"-*.part")
	if err != nil {
		return err
	}
	defer func() {
		if tmp != nil {
			tmp.Close()
			os.Remove(tmp.Name())
		}
	}()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(r, wantSize+1))
	if err != nil {
		return err
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if n != wantSize || sum != wantSHA {
		return fmt.Errorf("%w: got %d bytes sha256 %s", ErrHashMismatch, n, sum)
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	final := BlobPath(volPath, id)
	if err := os.MkdirAll(filepath.Dir(final), 0o750); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), final); err != nil {
		return err
	}
	tmp = nil
	return nil
}

// ---- resumable uploads ----

// NewUploadID returns an id for an upload session.
func NewUploadID() string { return newBlobID() }

// PartPath is where the data of an upload session collects.
func PartPath(vol *db.Volume, id string) string {
	return filepath.Join(vol.Path, "tmp", "upload-"+id+".part")
}

// ErrOffset means a chunk does not start where the received data ends.
var ErrOffset = errors.New("chunk does not continue the upload")

// AppendPart adds a chunk at offset to an upload's partial file, never
// beyond max bytes in all, and returns the size the file has afterwards.
// A chunk cut off midway keeps what arrived, so the client resumes there.
func AppendPart(path string, offset int64, r io.Reader, max int64) (int64, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o640)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return 0, err
	}
	if offset != size {
		return size, ErrOffset
	}
	n, err := io.Copy(f, io.LimitReader(r, max-size))
	if serr := f.Sync(); err == nil {
		err = serr
	}
	return size + n, err
}

// PartSize returns how much of an upload arrived.
func PartSize(path string) int64 {
	fi, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return fi.Size()
}

// AdoptPart turns a complete partial file into a blob, after checking its
// size and SHA-256 like Receive does.
func (s *Storage) AdoptPart(vol *db.Volume, path string, wantSize int64, wantSHA string) (*Received, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	h := sha256.New()
	n, err := io.Copy(h, f)
	f.Close()
	if err != nil {
		return nil, err
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if n != wantSize || sum != wantSHA {
		os.Remove(path)
		return nil, fmt.Errorf("%w: got %d bytes sha256 %s", ErrHashMismatch, n, sum)
	}
	id := newBlobID()
	final := BlobPath(vol.Path, id)
	if err := os.MkdirAll(filepath.Dir(final), 0o750); err != nil {
		return nil, err
	}
	if err := os.Rename(path, final); err != nil {
		return nil, err
	}
	return &Received{ID: id, Volume: vol, Size: n, SHA256: sum, path: final}, nil
}

// ExpireUploads drops upload sessions started before cutoff and their
// partial files.
func (s *Storage) ExpireUploads(ctx context.Context, cutoff time.Time) {
	old, err := s.db.ExpiredUploadSessions(ctx, cutoff)
	if err != nil {
		slog.Error("expire upload sessions", "err", err)
		return
	}
	for _, u := range old {
		if vol, err := s.db.GetVolume(ctx, u.VolumeID); err == nil {
			os.Remove(PartPath(vol, u.ID))
		}
	}
}

// Open opens a committed blob for reading.
func (s *Storage) Open(ctx context.Context, blobID string) (*os.File, error) {
	volPath, err := s.db.BlobLocation(ctx, blobID)
	if err != nil {
		return nil, err
	}
	return os.Open(BlobPath(volPath, blobID))
}

// RunGC deletes unreferenced blobs. A grace period lets downloads that
// started before the blob was replaced finish.
func (s *Storage) RunGC(ctx context.Context, grace, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		s.collect(ctx, grace)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (s *Storage) collect(ctx context.Context, grace time.Duration) {
	s.gc.Lock()
	defer s.gc.Unlock()
	for {
		dead, err := s.db.DeadBlobs(ctx, time.Now().Add(-grace), 500)
		if err != nil {
			slog.Error("blob gc", "err", err)
			return
		}
		for _, d := range dead {
			if err := os.Remove(BlobPath(d.Path, d.ID)); err != nil && !os.IsNotExist(err) {
				slog.Warn("blob gc: remove", "blob", d.ID, "err", err)
				continue
			}
			if err := s.db.ForgetBlob(ctx, d.ID); err != nil {
				slog.Error("blob gc: forget", "blob", d.ID, "err", err)
			}
		}
		if len(dead) < 500 {
			return
		}
	}
}

// RunOrphanSweep removes files the database does not know (see SweepOrphans)
// 10 minutes after start and then daily, until ctx ends.
func (s *Storage) RunOrphanSweep(ctx context.Context) {
	wait := 10 * time.Minute
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		s.SweepOrphans(ctx, time.Hour, 24*time.Hour)
		wait = 24 * time.Hour
	}
}

// SweepOrphans deletes, on every volume, blob files that have no blobs row
// and were last written more than grace ago (an upload's file exists briefly
// before its row), and files in tmp older than tmpGrace (uploads cut off by
// a crash). If most files on a volume look orphaned, the volume probably
// belongs to another database, so nothing is deleted there.
func (s *Storage) SweepOrphans(ctx context.Context, grace, tmpGrace time.Duration) {
	vols, err := s.db.ListVolumes(ctx)
	if err != nil {
		slog.Error("orphan sweep", "err", err)
		return
	}
	for _, v := range vols {
		if _, err := os.Stat(v.Path); err != nil {
			continue // not mounted here
		}
		known, err := s.db.BlobIDs(ctx, v.ID)
		if err != nil {
			slog.Error("orphan sweep", "volume", v.Name, "err", err)
			return
		}
		type orphan struct {
			path string
			size int64
		}
		var orphans []orphan
		total := 0
		now := time.Now()
		filepath.WalkDir(v.Path, func(p string, d fs.DirEntry, err error) error {
			if err != nil || ctx.Err() != nil {
				return nil
			}
			rel, _ := filepath.Rel(v.Path, p)
			if d.IsDir() {
				if rel == "tmp" {
					return filepath.SkipDir
				}
				return nil
			}
			id := d.Name()
			if len(id) != 32 || rel != BlobPath("", id) {
				return nil // not a blob
			}
			total++
			if known[id] {
				return nil
			}
			if fi, err := d.Info(); err == nil && now.Sub(fi.ModTime()) > grace {
				orphans = append(orphans, orphan{p, fi.Size()})
			}
			return nil
		})
		if len(orphans) > 0 && total > 20 && 2*len(orphans) > total {
			slog.Warn("orphan sweep: most files on this volume are unknown to the database; is it shared with another server? Nothing deleted",
				"volume", v.Name, "path", v.Path, "files", total, "unknown", len(orphans))
			continue
		}
		var freed int64
		removed := 0
		for _, o := range orphans {
			if err := os.Remove(o.path); err == nil {
				freed += o.size
				removed++
			}
		}
		if ents, err := os.ReadDir(filepath.Join(v.Path, "tmp")); err == nil {
			for _, e := range ents {
				if fi, err := e.Info(); err == nil && !e.IsDir() && now.Sub(fi.ModTime()) > tmpGrace {
					if os.Remove(filepath.Join(v.Path, "tmp", e.Name())) == nil {
						freed += fi.Size()
						removed++
					}
				}
			}
		}
		if removed > 0 {
			slog.Info("orphan sweep: removed files unknown to the database", "volume", v.Name, "files", removed, "bytes", freed)
		}
	}
}
