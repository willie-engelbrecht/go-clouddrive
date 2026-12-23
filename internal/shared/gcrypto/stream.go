package gcrypto

import (
	"bufio"
	"crypto/cipher"
	"encoding/binary"
	"errors"
	"io"

	"github.com/klauspost/compress/zstd"
)

// Encrypted file layout:
//
//	header: magic "GCD1" | wrapped file key (60 bytes) | nonce prefix (7 bytes)
//	chunks: AES-256-GCM(file key) of up to ChunkSize plaintext bytes each
//
// Chunk nonce = prefix(7) || chunk counter (4, big endian) || final flag (1).
// The header is the additional data of every chunk. The final flag means a
// truncated file, or chunks that were reordered, fail to decrypt.
//
// With magic "GCD2" the encrypted bytes are a zstd stream of the content:
// compressed, then encrypted. The magic is part of the header, so it is
// authenticated like the rest.
const (
	ChunkSize   = 1 << 20
	magic       = "GCD1"
	magicZstd   = "GCD2"
	prefixSize  = 7
	wrappedSize = 12 + KeySize + 16
	HeaderSize  = len(magic) + wrappedSize + prefixSize
	tagSize     = 16
)

// ErrCorrupt is returned when encrypted data fails authentication or is
// truncated.
var ErrCorrupt = errors.New("gcrypto: encrypted data is corrupt or truncated")

// CipherSize returns the encrypted size of a plaintext of the given size
// (not compressed).
func CipherSize(plain int64) int64 {
	chunks := (plain + ChunkSize - 1) / ChunkSize
	if chunks == 0 {
		chunks = 1
	}
	return int64(HeaderSize) + plain + chunks*tagSize
}

type encWriter struct {
	dst    io.Writer
	aead   cipher.AEAD
	header []byte
	nonce  [12]byte
	count  uint32
	buf    []byte
	closed bool
}

// NewEncryptWriter returns a writer that encrypts everything written to it
// with a fresh file key wrapped by spaceKey. Close must be called to write
// the final chunk; it does not close dst.
func NewEncryptWriter(dst io.Writer, spaceKey []byte) (io.WriteCloser, error) {
	return newEncWriter(dst, spaceKey, magic)
}

// NewCompressingEncryptWriter is NewEncryptWriter for content that is
// compressed with zstd before it is encrypted. NewDecryptReader
// decompresses it again.
func NewCompressingEncryptWriter(dst io.Writer, spaceKey []byte) (io.WriteCloser, error) {
	enc, err := newEncWriter(dst, spaceKey, magicZstd)
	if err != nil {
		return nil, err
	}
	zw, err := zstd.NewWriter(enc, zstd.WithEncoderConcurrency(1))
	if err != nil {
		return nil, err
	}
	return &zstdWriter{zw, enc}, nil
}

type zstdWriter struct {
	zw  *zstd.Encoder
	enc *encWriter
}

func (w *zstdWriter) Write(p []byte) (int, error) { return w.zw.Write(p) }

func (w *zstdWriter) Close() error {
	if err := w.zw.Close(); err != nil {
		return err
	}
	return w.enc.Close()
}

func newEncWriter(dst io.Writer, spaceKey []byte, magic string) (*encWriter, error) {
	fileKey := NewKey()
	wrapped, err := Wrap(spaceKey, fileKey)
	if err != nil {
		return nil, err
	}
	aead, err := newGCM(fileKey)
	if err != nil {
		return nil, err
	}
	w := &encWriter{dst: dst, aead: aead, buf: make([]byte, 0, ChunkSize+1)}
	prefix := random(prefixSize)
	w.header = append(append([]byte(magic), wrapped...), prefix...)
	copy(w.nonce[:], prefix)
	if _, err := dst.Write(w.header); err != nil {
		return nil, err
	}
	return w, nil
}

func (w *encWriter) Write(p []byte) (int, error) {
	if w.closed {
		return 0, errors.New("gcrypto: write after close")
	}
	n := 0
	for len(p) > 0 {
		// A chunk is only flushed once we know more data follows it, so the
		// last chunk can always be marked final in Close.
		if len(w.buf) == ChunkSize {
			if err := w.flush(false); err != nil {
				return n, err
			}
		}
		k := min(ChunkSize-len(w.buf), len(p))
		w.buf = append(w.buf, p[:k]...)
		p = p[k:]
		n += k
	}
	return n, nil
}

func (w *encWriter) flush(final bool) error {
	binary.BigEndian.PutUint32(w.nonce[prefixSize:], w.count)
	w.nonce[11] = 0
	if final {
		w.nonce[11] = 1
	}
	out := w.aead.Seal(nil, w.nonce[:], w.buf, w.header)
	w.count++
	w.buf = w.buf[:0]
	_, err := w.dst.Write(out)
	return err
}

func (w *encWriter) Close() error {
	if w.closed {
		return nil
	}
	w.closed = true
	return w.flush(true)
}

type decReader struct {
	src    *bufio.Reader
	aead   cipher.AEAD
	header []byte
	nonce  [12]byte
	count  uint32
	in     []byte
	out    []byte
	done   bool
}

// NewDecryptReader returns a reader yielding the plaintext of an encrypted
// stream, decompressed if it was compressed. Reads fail with ErrCorrupt if
// the data was modified or truncated.
func NewDecryptReader(src io.Reader, spaceKey []byte) (io.Reader, error) {
	r := &decReader{src: bufio.NewReaderSize(src, 64*1024), in: make([]byte, ChunkSize+tagSize)}
	r.header = make([]byte, HeaderSize)
	if _, err := io.ReadFull(r.src, r.header); err != nil {
		return nil, ErrCorrupt
	}
	compressed := string(r.header[:len(magic)]) == magicZstd
	if !compressed && string(r.header[:len(magic)]) != magic {
		return nil, ErrCorrupt
	}
	fileKey, err := Unwrap(spaceKey, r.header[len(magic):len(magic)+wrappedSize])
	if err != nil {
		return nil, err
	}
	if r.aead, err = newGCM(fileKey); err != nil {
		return nil, err
	}
	copy(r.nonce[:], r.header[len(magic)+wrappedSize:])
	if !compressed {
		return r, nil
	}
	rec := &errRecorder{r: r}
	zr, err := zstd.NewReader(rec, zstd.WithDecoderConcurrency(1))
	if err != nil {
		return nil, err
	}
	return &zstdReader{zr: zr, src: rec}, nil
}

// zstdReader decompresses the plaintext of a "GCD2" stream. Errors of the
// encrypted stream (a broken download, ErrCorrupt) come through unchanged;
// a bad zstd stream, which only the key holder could have written, is
// reported as ErrCorrupt.
type zstdReader struct {
	zr  *zstd.Decoder
	src *errRecorder
	err error
}

func (r *zstdReader) Read(p []byte) (int, error) {
	if r.err != nil {
		return 0, r.err
	}
	n, err := r.zr.Read(p)
	if err != nil {
		if err != io.EOF {
			err = ErrCorrupt
			if r.src.err != nil {
				err = r.src.err
			}
		}
		r.err = err
		r.zr.Close()
	}
	return n, err
}

// errRecorder remembers the last error other than io.EOF its reader returned.
type errRecorder struct {
	r   io.Reader
	err error
}

func (e *errRecorder) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if err != nil && err != io.EOF {
		e.err = err
	}
	return n, err
}

func (r *decReader) Read(p []byte) (int, error) {
	for len(r.out) == 0 {
		if r.done {
			return 0, io.EOF
		}
		if err := r.next(); err != nil {
			return 0, err
		}
	}
	n := copy(p, r.out)
	r.out = r.out[n:]
	return n, nil
}

func (r *decReader) next() error {
	n, err := io.ReadFull(r.src, r.in)
	final := false
	switch {
	case err == io.ErrUnexpectedEOF || err == io.EOF:
		final = true
	case err != nil:
		return err
	default:
		if _, perr := r.src.Peek(1); perr == io.EOF {
			final = true
		} else if perr != nil {
			return perr
		}
	}
	if n < tagSize {
		return ErrCorrupt
	}
	binary.BigEndian.PutUint32(r.nonce[prefixSize:], r.count)
	r.nonce[11] = 0
	if final {
		r.nonce[11] = 1
	}
	plain, oerr := r.aead.Open(r.in[:0], r.nonce[:], r.in[:n], r.header)
	if oerr != nil {
		return ErrCorrupt
	}
	r.count++
	r.out = plain
	r.done = final
	return nil
}
