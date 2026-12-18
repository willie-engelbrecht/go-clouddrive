package server_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"go-clouddrive/internal/client/apiclient"
	"go-clouddrive/internal/shared/gcrypto"
	"go-clouddrive/internal/shared/proto"
)

// TestResumableUpload drives the chunked upload API by hand: a conflict is
// caught at the start, a chunk at the wrong offset is refused, a commit
// before all data arrived is refused, and a bad hash fails the commit.
func TestResumableUpload(t *testing.T) {
	srv, hs := newTestServer(t)
	c := login(t, srv, hs, "resume")
	c.key = gcrypto.NewKey()
	plain := make([]byte, 300_000)
	rand.Read(plain)
	ct, sha, mac := c.encrypt(plain)
	hdr := func(sha string) map[string]string {
		return map[string]string{proto.HeaderCipherSHA256: sha, proto.HeaderContentMAC: mac,
			proto.HeaderPlainSize: strconv.Itoa(len(plain)), proto.HeaderMTime: "1700000000000"}
	}
	start := func(p string, base int64, sha string, want int) string {
		return decode[proto.UploadStatus](t, c.do("POST", fmt.Sprintf("/spaces/%d/uploads?path=%s&base_version=%d",
			c.space, url.QueryEscape(p), base), nil, hdr(sha)), want).ID
	}
	chunk := func(id string, off, end int64, want int) int64 {
		return decode[proto.UploadStatus](t, c.do("PUT", fmt.Sprintf("/spaces/%d/uploads/%s?offset=%d", c.space, id, off),
			bytes.NewReader(ct[off:end]), nil), want).Received
	}

	c.upload("exists.bin", 0, []byte("x"), 200)
	start("exists.bin", 0, sha, http.StatusConflict)

	id := start("big.bin", 0, sha, 200)
	if got := chunk(id, 0, 100_000, 200); got != 100_000 {
		t.Fatalf("received %d", got)
	}
	if got := chunk(id, 50_000, 150_000, http.StatusRequestedRangeNotSatisfiable); got != 100_000 {
		t.Fatalf("wrong offset reported %d", got)
	}
	decode[any](t, c.do("POST", fmt.Sprintf("/spaces/%d/uploads/%s/commit", c.space, id), nil, nil), http.StatusRequestedRangeNotSatisfiable)
	st := decode[proto.UploadStatus](t, c.do("GET", fmt.Sprintf("/spaces/%d/uploads/%s", c.space, id), nil, nil), 200)
	chunk(id, st.Received, int64(len(ct)), 200)
	e := decode[proto.FileEntry](t, c.do("POST", fmt.Sprintf("/spaces/%d/uploads/%s/commit", c.space, id), nil, nil), 200)
	resp := c.do("GET", fmt.Sprintf("/spaces/%d/files/%d/content", c.space, e.ID), nil, nil)
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !bytes.Equal(got, ct) {
		t.Fatal("stored content differs from what was sent")
	}
	// The session is gone after the commit.
	decode[any](t, c.do("GET", fmt.Sprintf("/spaces/%d/uploads/%s", c.space, id), nil, nil), http.StatusNotFound)

	// Wrong hash: the commit fails and nothing is stored.
	id = start("bad.bin", 0, strings.Repeat("0", 64), 200)
	chunk(id, 0, int64(len(ct)), 200)
	decode[any](t, c.do("POST", fmt.Sprintf("/spaces/%d/uploads/%s/commit", c.space, id), nil, nil), http.StatusUnprocessableEntity)
	if _, ok := live(c.changes(0).Entries)["bad.bin"]; ok {
		t.Fatal("upload with a bad hash was committed")
	}
}

// TestResumableUploadClient checks that the client finishes a chunked upload
// when the connection fails mid-chunk: a proxy cuts every other chunk short.
func TestResumableUploadClient(t *testing.T) {
	srv, hs := newTestServer(t)
	c := login(t, srv, hs, "resume2")
	c.key = gcrypto.NewKey()
	// The client always names key version 1, so register the space key.
	salt, master := gcrypto.NewSalt(), gcrypto.NewKey()
	wm, _ := gcrypto.Wrap(gcrypto.DeriveKEK("pw", salt), master)
	ws, _ := gcrypto.Wrap(master, c.key)
	kb, _ := json.Marshal(proto.Keys{Salt: salt, WrappedMasterKey: wm, SpaceKeys: map[int64][]byte{c.space: ws}})
	decode[any](t, c.do("PUT", "/keys", bytes.NewReader(kb), nil), 204)
	oldT, oldC := apiclient.ResumableThreshold, apiclient.ChunkSize
	apiclient.ResumableThreshold, apiclient.ChunkSize = 64<<10, 32<<10
	t.Cleanup(func() { apiclient.ResumableThreshold, apiclient.ChunkSize = oldT, oldC })

	var chunks atomic.Int32
	flaky := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "PUT" && strings.Contains(r.URL.Path, "/uploads/") && chunks.Add(1)%2 == 0 {
			// Pass on part of the chunk, then fail like a dropped connection.
			r.Body = io.NopCloser(io.LimitReader(r.Body, 10_000))
			r.ContentLength = -1
			srv.Handler.ServeHTTP(httptest.NewRecorder(), r)
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		srv.Handler.ServeHTTP(w, r)
	}))
	defer flaky.Close()

	plain := make([]byte, 200_000)
	rand.Read(plain)
	ct, sha, mac := c.encrypt(plain)
	api, err := apiclient.New(flaky.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	api.SetSession(c.session)
	e, err := api.Upload(context.Background(), c.space, apiclient.UploadInfo{Path: "flaky.bin", PlainSize: int64(len(plain)),
		CipherSize: int64(len(ct)), MTime: 1700000000000, ContentMAC: mac, CipherSHA256: sha}, bytes.NewReader(ct))
	if err != nil {
		t.Fatal(err)
	}
	if chunks.Load() < 4 {
		t.Fatalf("only %d chunk requests: the upload was not chunked", chunks.Load())
	}
	resp := c.do("GET", fmt.Sprintf("/spaces/%d/files/%d/content", c.space, e.ID), nil, nil)
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !bytes.Equal(got, ct) {
		t.Fatal("stored content differs from what was sent")
	}
}
