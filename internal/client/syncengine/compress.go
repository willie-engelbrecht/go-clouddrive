package syncengine

import (
	"bytes"
	"errors"
	"io"
	"time"

	"github.com/klauspost/compress/zstd"

	"go-clouddrive/internal/shared/gcrypto"
)

// Content is compressed with zstd before it is encrypted, when that saves
// space. Whether it does is judged by the first sampleSize bytes: content
// that shrinks by less than 3% (photos, videos, archives) is stored as it is.
const sampleSize = 1 << 20

var sampler, _ = zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))

// compressible reports whether content starting with sample is worth
// compressing.
func compressible(sample []byte) bool {
	if len(sample) == 0 {
		return false
	}
	return len(sampler.EncodeAll(sample, nil)) <= len(sample)*97/100
}

// readSample reads up to sampleSize bytes of r.
func readSample(r io.Reader) ([]byte, error) {
	buf := make([]byte, sampleSize)
	n, err := io.ReadFull(r, buf)
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		err = nil
	}
	return buf[:n], err
}

// contentWriter encrypts content into dst, compressed if its start (sample)
// is compressible. Its compression is "zstd" or "none", as the upload
// declares it; dst's byte count is the size to upload.
type contentWriter struct {
	io.WriteCloser
	compression string
	dst         *countWriter
}

func newContentWriter(dst io.Writer, key, sample []byte) (*contentWriter, error) {
	cw := &countWriter{w: dst}
	if compressible(sample) {
		enc, err := gcrypto.NewCompressingEncryptWriter(cw, key)
		return &contentWriter{enc, "zstd", cw}, err
	}
	enc, err := gcrypto.NewEncryptWriter(cw, key)
	return &contentWriter{enc, "none", cw}, err
}

// size is the number of encrypted bytes written so far.
func (w *contentWriter) size() int64 { return w.dst.n }

type countWriter struct {
	w io.Writer
	n int64
}

func (c *countWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// sampled returns r with sample (already read from it) put back in front.
func sampled(sample []byte, r io.Reader) io.Reader {
	return io.MultiReader(bytes.NewReader(sample), r)
}

// compressLoop compresses the files uploaded before compression, one at a
// time, in every space this device can write to (see rewrite). Clients
// from before compression keep adding such files, so it looks again every
// few minutes.
func (e *Engine) compressLoop() {
	for {
		for _, sp := range e.spaces {
			if !sp.readOnly {
				e.compressSpace(sp)
			}
		}
		select {
		case <-e.ctx.Done():
			return
		case <-time.After(5 * time.Minute):
		}
	}
}

func (e *Engine) compressSpace(sp *space) {
	after := int64(0)
	for {
		list, err := e.api.UncheckedFiles(e.ctx, sp.id, after)
		if err != nil || len(list) == 0 {
			return
		}
		for _, en := range list {
			after = en.ID
			e.mu.Lock()
			paused := e.paused
			e.mu.Unlock()
			if paused || e.ctx.Err() != nil {
				return
			}
			if err := e.rewrite(sp, en, "compressed"); err != nil {
				e.log.Warn("compress", "path", sp.show(en.Path), "err", sp.hide(err))
			}
		}
	}
}
