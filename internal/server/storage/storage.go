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
	return s.db.CreateVolume(ctx, "default", abs, 0)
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

func blobPath(volPath, id string) string {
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
	tmp, err := os.CreateTemp(filepath.Join(vol.Path, "tmp"), id+"-*.part")
	if err != nil {
		return nil, err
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
		return nil, err
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if n != wantSize || sum != wantSHA {
		return nil, fmt.Errorf("%w: got %d bytes sha256 %s", ErrHashMismatch, n, sum)
	}
	if err := tmp.Sync(); err != nil {
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		return nil, err
	}
	final := blobPath(vol.Path, id)
	if err := os.MkdirAll(filepath.Dir(final), 0o750); err != nil {
		return nil, err
	}
	if err := os.Rename(tmp.Name(), final); err != nil {
		return nil, err
	}
	tmp = nil
	return &Received{ID: id, Volume: vol, Size: n, SHA256: sum, path: final}, nil
}

// Open opens a committed blob for reading.
func (s *Storage) Open(ctx context.Context, blobID string) (*os.File, error) {
	volPath, err := s.db.BlobLocation(ctx, blobID)
	if err != nil {
		return nil, err
	}
	return os.Open(blobPath(volPath, blobID))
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
	for {
		dead, err := s.db.DeadBlobs(ctx, time.Now().Add(-grace), 500)
		if err != nil {
			slog.Error("blob gc", "err", err)
			return
		}
		for _, d := range dead {
			if err := os.Remove(blobPath(d.Path, d.ID)); err != nil && !os.IsNotExist(err) {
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
