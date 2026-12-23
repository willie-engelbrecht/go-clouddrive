package server_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"go-clouddrive/internal/server/db"
	"go-clouddrive/internal/shared/gcrypto"
	"go-clouddrive/internal/shared/proto"
)

// encryptZstd is encrypt for compressed content.
func (c *client) encryptZstd(plain []byte) ([]byte, string, string) {
	var buf bytes.Buffer
	w, _ := gcrypto.NewCompressingEncryptWriter(&buf, c.key)
	w.Write(plain)
	w.Close()
	sum := sha256.Sum256(buf.Bytes())
	m := gcrypto.NewContentMAC(gcrypto.MACKey(c.key))
	m.Write(plain)
	return buf.Bytes(), hex.EncodeToString(sum[:]), hex.EncodeToString(m.Sum(nil))
}

// TestCompression checks compressed uploads: what the server accepts, what it
// records, the list of files still to compress, and their conversion in place.
func TestCompression(t *testing.T) {
	srv, hs := newTestServer(t)
	ctx := context.Background()
	c := login(t, srv, hs, "zoe")
	c.key = gcrypto.NewKey()
	text := []byte(strings.Repeat("compress me please ", 50000)) // 950 kB
	put := func(p string, base int64, ct []byte, hdr map[string]string, want int) proto.FileEntry {
		t.Helper()
		return decode[proto.FileEntry](t, c.do("PUT", fmt.Sprintf("/spaces/%d/files?path=%s&base_version=%d", c.space,
			url.QueryEscape(p), base), bytes.NewReader(ct), hdr), want)
	}
	hdr := func(sha, mac string, plain int, extra ...string) map[string]string {
		h := map[string]string{proto.HeaderCipherSHA256: sha, proto.HeaderContentMAC: mac,
			proto.HeaderPlainSize: strconv.Itoa(plain), proto.HeaderMTime: "1700000000000"}
		for i := 0; i+1 < len(extra); i += 2 {
			h[extra[i]] = extra[i+1]
		}
		return h
	}
	compression := func(p string) int {
		var n int
		srv.Store.DB.QueryRow(`SELECT compression FROM files WHERE space_id=? AND path=?`, c.space, p).Scan(&n)
		return n
	}

	// An old client: not checked, so it is listed for conversion.
	old := c.upload("old.txt", 0, text, 200)
	// zstd: stored at the compressed size.
	ct, sha, mac := c.encryptZstd(text)
	cs := strconv.Itoa(len(ct))
	z := put("new.txt", 0, ct, hdr(sha, mac, len(text), proto.HeaderCompression, "zstd", proto.HeaderCipherSize, cs), 200)
	if z.CipherSize != int64(len(ct)) || z.Size != int64(len(text)) || compression("new.txt") != db.CompressionZstd {
		t.Errorf("zstd upload: %+v, compression %d", z, compression("new.txt"))
	}
	// none: stored uncompressed, and checked.
	rawCT, rawSHA, rawMAC := c.encrypt([]byte("x"))
	put("raw.bin", 0, rawCT, hdr(rawSHA, rawMAC, 1, proto.HeaderCompression, "none"), 200)
	if compression("raw.bin") != db.CompressionNone || compression("old.txt") != db.CompressionUnchecked {
		t.Errorf("compression: raw %d, old %d", compression("raw.bin"), compression("old.txt"))
	}
	// Refused: an unknown method, a missing or impossible size.
	for _, extra := range [][]string{
		{proto.HeaderCompression, "lz4"},
		{proto.HeaderCompression, "zstd"},
		{proto.HeaderCompression, "zstd", proto.HeaderCipherSize, strconv.FormatInt(gcrypto.CipherSize(int64(len(text)+len(text)/128+1024))+1, 10)},
	} {
		put("bad.txt", 0, ct, hdr(sha, mac, len(text), extra...), http.StatusBadRequest)
	}

	// The download is the compressed content, which decrypts to the original.
	resp := c.do("GET", fmt.Sprintf("/spaces/%d/files/%d/content", c.space, z.ID), nil, nil)
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	r, err := gcrypto.NewDecryptReader(bytes.NewReader(got), c.key)
	if err != nil {
		t.Fatal(err)
	}
	if dec, err := io.ReadAll(r); err != nil || !bytes.Equal(dec, text) || resp.ContentLength != int64(len(ct)) {
		t.Fatalf("download: %v, %d bytes", err, resp.ContentLength)
	}

	// Totals: the current files before and after compression, one not checked.
	tot, err := srv.Store.Totals(ctx)
	if err != nil || tot.FilesUnchecked != 1 || tot.StoredPlain != int64(2*len(text)+1) ||
		tot.FilesStored != gcrypto.CipherSize(int64(len(text)))+int64(len(ct))+gcrypto.CipherSize(1) {
		t.Errorf("totals: %+v, %v", tot, err)
	}

	// Transfers keep both sizes.
	ts, _ := srv.Store.ListTransfers(ctx, 10, "new.txt")
	if len(ts) < 2 || !ts[0].PlainBytes.Valid || ts[0].PlainBytes.Int64 != int64(len(text)) || ts[0].Bytes != int64(len(ct)) {
		t.Errorf("transfers: %+v", ts)
	}

	// The conversion: listed, replaced in place without keeping a version,
	// and no longer listed.
	list := decode[[]proto.FileEntry](t, c.do("GET", fmt.Sprintf("/spaces/%d/unchecked-files?after=0", c.space), nil, nil), 200)
	if len(list) != 1 || list[0].ID != old.ID {
		t.Fatalf("unchecked: %+v", list)
	}
	conv := put("old.txt", old.Version, ct, hdr(sha, mac, len(text), proto.HeaderCompression, "zstd", proto.HeaderCipherSize, cs,
		proto.HeaderReencrypt, "1"), 200)
	if conv.ContentMAC != old.ContentMAC || compression("old.txt") != db.CompressionZstd {
		t.Errorf("converted: %+v, compression %d", conv, compression("old.txt"))
	}
	if vs, _ := srv.Store.Versions(ctx, c.space, "old.txt"); len(vs) != 0 {
		t.Errorf("conversion kept %d versions", len(vs))
	}
	if list := decode[[]proto.FileEntry](t, c.do("GET", fmt.Sprintf("/spaces/%d/unchecked-files?after=0", c.space), nil, nil), 200); len(list) != 0 {
		t.Errorf("still unchecked: %+v", list)
	}

	// A resumable upload keeps the compression too.
	id := decode[proto.UploadStatus](t, c.do("POST", fmt.Sprintf("/spaces/%d/uploads?path=big.txt&base_version=0", c.space), nil,
		hdr(sha, mac, len(text), proto.HeaderCompression, "zstd", proto.HeaderCipherSize, cs)), 200).ID
	decode[proto.UploadStatus](t, c.do("PUT", fmt.Sprintf("/spaces/%d/uploads/%s?offset=0", c.space, id), bytes.NewReader(ct), nil), 200)
	e := decode[proto.FileEntry](t, c.do("POST", fmt.Sprintf("/spaces/%d/uploads/%s/commit", c.space, id), nil, nil), 200)
	if e.CipherSize != int64(len(ct)) || compression("big.txt") != db.CompressionZstd {
		t.Errorf("resumable: %+v, compression %d", e, compression("big.txt"))
	}

	// A new version keeps the old one's compression in the history, and
	// restoring it brings it back.
	put("new.txt", z.Version, rawCT, hdr(rawSHA, rawMAC, 1, proto.HeaderCompression, "none"), 200)
	vs, _ := srv.Store.Versions(ctx, c.space, "new.txt")
	if len(vs) != 1 {
		t.Fatalf("versions of new.txt: %+v", vs)
	}
	if _, _, err := srv.Store.Restore(ctx, c.space, 0, 0, vs[0].ID, ""); err != nil {
		t.Fatal(err)
	}
	if compression("new.txt") != db.CompressionZstd {
		t.Errorf("restored version: compression %d", compression("new.txt"))
	}
}
