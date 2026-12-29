package server_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"go-clouddrive/internal/server"
	"go-clouddrive/internal/server/config"
	"go-clouddrive/internal/server/db"
	"go-clouddrive/internal/shared/gcrypto"
	"go-clouddrive/internal/shared/proto"
)

// newTestServer starts a server against a fresh DB_TEST_NAME database.
// Set GOCD_TEST_ENV to an env file, or the test reads ../../.env.
func newTestServer(t *testing.T) (*server.Server, *httptest.Server) {
	t.Helper()
	return newTestServerDB(t, "_srv")
}

// newTestServerDB is newTestServer with a database of its own, named by suffix.
func newTestServerDB(t *testing.T, suffix string) (*server.Server, *httptest.Server) {
	t.Helper()
	envFile := os.Getenv("GOCD_TEST_ENV")
	if envFile == "" {
		envFile = "../../.env"
	}
	cfg, err := config.Load(envFile)
	if err != nil {
		t.Skipf("no database configured: %v", err)
	}
	testDB := os.Getenv("DB_TEST_NAME")
	if testDB == "" {
		testDB = "gocd_test"
	}
	testDB += suffix // each test package gets its own database (they run in parallel)
	if testDB == cfg.DBName {
		t.Fatal("DB_TEST_NAME must differ from DB_NAME: the test drops it")
	}
	root, err := sql.Open("mysql", cfg.DSN(""))
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if _, err := root.Exec("DROP DATABASE IF EXISTS `" + testDB + "`"); err != nil {
		t.Skipf("cannot reach test database: %v", err)
	}
	if _, err := root.Exec("CREATE DATABASE `" + testDB + "` CHARACTER SET utf8mb4 COLLATE utf8mb4_bin"); err != nil {
		t.Fatal(err)
	}
	cfg.AdminUser, cfg.AdminPassword = "admin", "adminpass123"
	cfg.DefaultVolumePath = t.TempDir()
	cfg.MaxTransfersPerUser = 4
	srv, err := server.New(context.Background(), cfg, testDB)
	if err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewServer(srv.Handler)
	t.Cleanup(func() {
		hs.Close()
		srv.Store.Close()
	})
	return srv, hs
}

type client struct {
	t       *testing.T
	base    string
	session string
	space   int64
	key     []byte
}

func (c *client) do(method, path string, body io.Reader, hdr map[string]string) *http.Response {
	c.t.Helper()
	req, _ := http.NewRequest(method, c.base+path, body)
	if c.session != "" {
		req.Header.Set("Authorization", "Bearer "+c.session)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	if br, ok := body.(*bytes.Reader); ok {
		req.ContentLength = int64(br.Len())
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	return resp
}

func decode[T any](t *testing.T, resp *http.Response, wantStatus int) T {
	t.Helper()
	defer resp.Body.Close()
	var v T
	if resp.StatusCode != wantStatus {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("%s %s: status %d, want %d: %s", resp.Request.Method, resp.Request.URL.Path, resp.StatusCode, wantStatus, b)
	}
	json.NewDecoder(resp.Body).Decode(&v)
	return v
}

func login(t *testing.T, srv *server.Server, hs *httptest.Server, username string) *client {
	t.Helper()
	ctx := context.Background()
	u, err := srv.Store.GetUserByName(ctx, username)
	if err != nil {
		u, err = srv.Store.CreateUser(ctx, username, "user", 0)
		if err != nil {
			t.Fatal(err)
		}
	}
	tok, err := srv.Store.CreateToken(ctx, u.ID, "test")
	if err != nil {
		t.Fatal(err)
	}
	c := &client{t: t, base: hs.URL + proto.APIPrefix}
	b, _ := json.Marshal(proto.LoginRequest{Username: username, Token: tok, DeviceName: "test-device", OS: "test"})
	lr := decode[proto.LoginResponse](t, c.do("POST", "/login", bytes.NewReader(b), nil), 200)
	c.session = lr.Session
	c.space = lr.Spaces[0].ID
	return c
}

// encrypt returns ciphertext, its sha256 and the content MAC.
func (c *client) encrypt(plain []byte) ([]byte, string, string) {
	var buf bytes.Buffer
	w, _ := gcrypto.NewEncryptWriter(&buf, c.key)
	w.Write(plain)
	w.Close()
	sum := sha256.Sum256(buf.Bytes())
	m := gcrypto.NewContentMAC(gcrypto.MACKey(c.key))
	m.Write(plain)
	return buf.Bytes(), hex.EncodeToString(sum[:]), hex.EncodeToString(m.Sum(nil))
}

func (c *client) upload(p string, base int64, plain []byte, wantStatus int) proto.FileEntry {
	c.t.Helper()
	ct, sha, mac := c.encrypt(plain)
	return decode[proto.FileEntry](c.t, c.do("PUT", fmt.Sprintf("/spaces/%d/files?path=%s&base_version=%d", c.space, url.QueryEscape(p), base),
		bytes.NewReader(ct), map[string]string{
			proto.HeaderCipherSHA256: sha, proto.HeaderContentMAC: mac,
			proto.HeaderPlainSize: strconv.Itoa(len(plain)), proto.HeaderMTime: "1700000000000",
		}), wantStatus)
}

func (c *client) changes(since int64) proto.ChangesResponse {
	return decode[proto.ChangesResponse](c.t, c.do("GET", fmt.Sprintf("/spaces/%d/changes?since=%d", c.space, since), nil, nil), 200)
}

func live(entries []proto.FileEntry) map[string]proto.FileEntry {
	m := map[string]proto.FileEntry{}
	for _, e := range entries {
		if !e.Deleted {
			m[e.Path] = e
		} else {
			delete(m, e.Path)
		}
	}
	return m
}

func TestSyncAPI(t *testing.T) {
	srv, hs := newTestServer(t)
	c := login(t, srv, hs, "alice")

	// --- keys: first device sets them, a second write with another key fails.
	c.key = gcrypto.NewKey()
	salt := gcrypto.NewSalt()
	master := gcrypto.NewKey()
	wm, _ := gcrypto.Wrap(gcrypto.DeriveKEK("pw", salt), master)
	ws, _ := gcrypto.Wrap(master, c.key)
	kb, _ := json.Marshal(proto.Keys{Salt: salt, WrappedMasterKey: wm, SpaceKeys: map[int64][]byte{c.space: ws}})
	decode[any](t, c.do("PUT", "/keys", bytes.NewReader(kb), nil), 204)
	other, _ := gcrypto.Wrap(gcrypto.DeriveKEK("pw2", salt), gcrypto.NewKey())
	kb2, _ := json.Marshal(proto.Keys{Salt: salt, WrappedMasterKey: other})
	decode[any](t, c.do("PUT", "/keys", bytes.NewReader(kb2), nil), 409)

	// A second device gets the same keys back.
	c2 := login(t, srv, hs, "alice")
	k := decode[proto.Keys](t, c2.do("GET", "/keys", nil, nil), 200)
	m2, err := gcrypto.Unwrap(gcrypto.DeriveKEK("pw", k.Salt), k.WrappedMasterKey)
	if err != nil {
		t.Fatal(err)
	}
	c2.key, err = gcrypto.Unwrap(m2, k.SpaceKeys[c2.space])
	if err != nil || !bytes.Equal(c2.key, c.key) {
		t.Fatal("second device could not unwrap the space key")
	}

	// --- WebSocket: device 2 is notified of device 1's upload.
	wsURL := strings.Replace(hs.URL, "http", "ws", 1) + proto.APIPrefix + "/ws"
	conn, _, err := websocket.Dial(context.Background(), wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + c2.session}}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	time.Sleep(100 * time.Millisecond) // let the server subscribe

	// --- upload, nested path creates parent dirs.
	plain := make([]byte, 3*gcrypto.ChunkSize+99)
	rand.Read(plain)
	e := c.upload("docs/report/big.bin", 0, plain, 200)
	if e.Version != 1 || e.Size != int64(len(plain)) {
		t.Fatalf("bad entry %+v", e)
	}
	rctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	_, msg, err := conn.Read(rctx)
	cancel()
	if err != nil {
		t.Fatalf("no websocket event: %v", err)
	}
	var ev proto.Event
	json.Unmarshal(msg, &ev)
	if ev.SpaceID != c.space || ev.Seq < e.Seq {
		t.Fatalf("bad event %+v", ev)
	}

	ch := c2.changes(0)
	files := live(ch.Entries)
	if !files["docs"].IsDir || !files["docs/report"].IsDir || files["docs/report/big.bin"].ID != e.ID {
		t.Fatalf("unexpected changes: %+v", files)
	}

	// --- download and verify hash, decrypt.
	resp := c2.do("GET", fmt.Sprintf("/spaces/%d/files/%d/content?version=%d", c2.space, e.ID, e.Version), nil, nil)
	ct, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("download status %d", resp.StatusCode)
	}
	sum := sha256.Sum256(ct)
	if hex.EncodeToString(sum[:]) != resp.Header.Get(proto.HeaderCipherSHA256) {
		t.Fatal("download hash mismatch")
	}
	r, _ := gcrypto.NewDecryptReader(bytes.NewReader(ct), c2.key)
	got, err := io.ReadAll(r)
	if err != nil || !bytes.Equal(got, plain) {
		t.Fatal("downloaded content differs")
	}

	// --- conflict: stale base version is rejected, current one accepted.
	e2 := c.upload("docs/report/big.bin", 1, []byte("v2"), 200)
	c2.upload("docs/report/big.bin", 1, []byte("from device 2"), 409)
	if e2.Version != 2 {
		t.Fatalf("version %d, want 2", e2.Version)
	}
	// Old version is gone.
	decode[any](t, c.do("GET", fmt.Sprintf("/spaces/%d/files/%d/content?version=1", c.space, e.ID), nil, nil), 410)

	// --- hash mismatch is rejected and nothing is committed.
	ctBad, _, mac := c.encrypt([]byte("hello"))
	decode[any](t, c.do("PUT", fmt.Sprintf("/spaces/%d/files?path=x.txt", c.space), bytes.NewReader(ctBad), map[string]string{
		proto.HeaderCipherSHA256: strings.Repeat("0", 64), proto.HeaderContentMAC: mac,
		proto.HeaderPlainSize: "5", proto.HeaderMTime: "0"}), 422)
	if _, ok := live(c.changes(0).Entries)["x.txt"]; ok {
		t.Fatal("rejected upload was committed")
	}

	// --- move a directory, then delete it.
	c.upload("docs/a.txt", 0, []byte("a"), 200)
	seqBefore := c.changes(0).Seq
	decode[any](t, c.do("POST", fmt.Sprintf("/spaces/%d/move", c.space), strings.NewReader(`{"from":"docs","to":"archive/docs"}`), nil), 200)
	files = live(c.changes(0).Entries)
	if _, ok := files["docs/a.txt"]; ok {
		t.Fatal("source still present after move")
	}
	if files["archive/docs/report/big.bin"].ContentMAC != e2.ContentMAC || files["archive/docs/a.txt"].Size != 1 {
		t.Fatalf("move lost content: %+v", files)
	}
	inc := c.changes(seqBefore)
	if len(inc.Entries) == 0 || inc.Seq <= seqBefore {
		t.Fatal("incremental changes missing")
	}
	decode[any](t, c.do("DELETE", fmt.Sprintf("/spaces/%d/files?path=archive", c.space), nil, nil), 200)
	if n := len(live(c.changes(0).Entries)); n != 0 {
		t.Fatalf("%d entries left after deleting everything", n)
	}

	// --- unauthenticated and foreign-space access.
	anon := &client{t: t, base: c.base}
	decode[any](t, anon.do("GET", fmt.Sprintf("/spaces/%d/changes", c.space), nil, nil), 401)
	bob := login(t, srv, hs, "bob")
	decode[any](t, bob.do("GET", fmt.Sprintf("/spaces/%d/changes", c.space), nil, nil), 404)

	// --- read-only users and quotas.
	ctx := context.Background()
	bu, _ := srv.Store.GetUserByName(ctx, "bob")
	bob.key = gcrypto.NewKey()
	srv.Store.UpdateUser(ctx, bu.ID, "user", false, true, true, 0)
	bob.upload("x", 0, []byte("x"), 403)
	srv.Store.UpdateUser(ctx, bu.ID, "user", false, false, true, 10)
	bob.upload("x", 0, []byte("0123456789abc"), 507)
	bob.upload("x", 0, []byte("0123"), 200)

	// --- revoked device loses access.
	srv.Store.RevokeDevice(ctx, deviceOf(t, srv, bob))
	decode[any](t, bob.do("GET", "/spaces", nil, nil), 401)
}

func deviceOf(t *testing.T, srv *server.Server, c *client) int64 {
	var id int64
	if err := srv.Store.DB.QueryRow(`SELECT device_id FROM sessions WHERE token_hash=?`, hashOf(c.session)).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func hashOf(s string) []byte { h := sha256.Sum256([]byte(s)); return h[:] }

func TestParallelUploadsAreLimited(t *testing.T) {
	srv, hs := newTestServer(t)
	c := login(t, srv, hs, "carol")
	c.key = gcrypto.NewKey()
	results := make(chan int, 20)
	for i := range 20 {
		go func() {
			plain := make([]byte, 2<<20)
			ct, sha, mac := c.encrypt(plain)
			resp := c.do("PUT", fmt.Sprintf("/spaces/%d/files?path=f%d", c.space, i), bytes.NewReader(ct), map[string]string{
				proto.HeaderCipherSHA256: sha, proto.HeaderContentMAC: mac,
				proto.HeaderPlainSize: strconv.Itoa(len(plain)), proto.HeaderMTime: "0"})
			resp.Body.Close()
			results <- resp.StatusCode
		}()
	}
	counts := map[int]int{}
	for range 20 {
		counts[<-results]++
	}
	if counts[200] == 0 || counts[200]+counts[429] != 20 {
		t.Fatalf("unexpected statuses %v", counts)
	}
	t.Logf("statuses: %v", counts)
}

// TestChangesNotSkippedUnderLoad polls the change feed while uploads commit
// concurrently; every upload must eventually be seen through the cursor.
func TestChangesNotSkippedUnderLoad(t *testing.T) {
	srv, hs := newTestServer(t)
	srv.Store.DB.SetMaxOpenConns(50)
	c := login(t, srv, hs, "erin")
	c.key = gcrypto.NewKey()
	const n = 60
	done := make(chan bool)
	go func() {
		sem := make(chan struct{}, 3) // stay under the per-user transfer limit
		finished := make(chan bool, n)
		for i := range n {
			sem <- struct{}{}
			go func() {
				defer func() { <-sem }()
				ct, sha, mac := c.encrypt([]byte(fmt.Sprint(i)))
				resp := c.do("PUT", fmt.Sprintf("/spaces/%d/files?path=load/f%d", c.space, i), bytes.NewReader(ct), map[string]string{
					proto.HeaderCipherSHA256: sha, proto.HeaderContentMAC: mac,
					proto.HeaderPlainSize: strconv.Itoa(len(fmt.Sprint(i))), proto.HeaderMTime: "0"})
				resp.Body.Close()
				finished <- resp.StatusCode == 200
			}()
		}
		for range n {
			if !<-finished {
				t.Error("an upload failed")
			}
		}
		close(done)
	}()
	seen := map[string]bool{}
	var cursor int64
	poll := func() {
		ch := c.changes(cursor)
		for _, e := range ch.Entries {
			seen[e.Path] = true
		}
		cursor = ch.Seq
	}
	for running := true; running; {
		select {
		case <-done:
			running = false
		default:
		}
		poll()
	}
	poll()
	for i := range n {
		if !seen[fmt.Sprintf("load/f%d", i)] {
			t.Errorf("load/f%d was never returned by the change feed", i)
		}
	}
}

func TestAdminUI(t *testing.T) {
	_, hs := newTestServer(t)
	jar, _ := cookiejar.New(nil)
	hc := &http.Client{Jar: jar}

	resp, _ := hc.Get(hs.URL + "/admin/")
	resp.Body.Close()
	if resp.Request.URL.Path != "/admin/login" {
		t.Fatal("dashboard not protected")
	}
	resp, _ = hc.PostForm(hs.URL+"/admin/login", url.Values{"username": {"admin"}, "password": {"adminpass123"}})
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !bytes.Contains(body, []byte("Dashboard")) {
		t.Fatalf("login failed: %s", body)
	}
	csrf := regexp.MustCompile(`name="csrf" value="([^"]+)"`).FindSubmatch(body)
	if csrf == nil {
		t.Fatal("no csrf token")
	}

	// Without CSRF token: rejected.
	resp, _ = hc.PostForm(hs.URL+"/admin/users", url.Values{"username": {"dave"}, "role": {"user"}})
	resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Fatalf("missing csrf accepted: %d", resp.StatusCode)
	}
	resp, _ = hc.PostForm(hs.URL+"/admin/users", url.Values{"csrf": {string(csrf[1])}, "username": {"dave"}, "role": {"user"}, "quota_gb": {"1.5"}})
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if !bytes.Contains(body, []byte("User dave created")) {
		t.Fatalf("create user failed: %s", body)
	}
	if !regexp.MustCompile(`<a href="/admin/tokens\?user=\d+">Generate a token</a>`).Match(body) {
		t.Errorf("no token link after creating a user: %s", body)
	}
	for _, p := range []string{"/admin/install", "/admin/tokens", "/admin/devices", "/admin/volumes", "/admin/backups", "/admin/transfers", "/static/favicon.svg"} {
		resp, _ := hc.Get(hs.URL + p)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Errorf("%s: status %d", p, resp.StatusCode)
		}
	}
	if !strings.Contains(getBody(t, hc, hs.URL+"/admin/volumes"), "Default Volume") {
		t.Error("no default volume after the first start")
	}
}

// adminClient signs in to the admin UI.
func adminClient(t *testing.T, hs *httptest.Server) *http.Client {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	hc := &http.Client{Jar: jar}
	resp, err := hc.PostForm(hs.URL+"/admin/login", url.Values{"username": {"admin"}, "password": {"adminpass123"}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return hc
}

func getBody(t *testing.T, hc *http.Client, u string) string {
	t.Helper()
	resp, err := hc.Get(u)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		t.Fatalf("%s: status %d: %s", u, resp.StatusCode, b)
	}
	return string(b)
}

func TestDeviceVersionAndDashboardFilter(t *testing.T) {
	srv, hs := newTestServer(t)
	ctx := context.Background()

	// Two devices: "erin" uploads, "frank" only signs in.
	signIn := func(username, device, version string) (*client, int64) {
		u, err := srv.Store.CreateUser(ctx, username, "user", 0)
		if err != nil {
			t.Fatal(err)
		}
		tok, _ := srv.Store.CreateToken(ctx, u.ID, "test")
		c := &client{t: t, base: hs.URL + proto.APIPrefix, key: gcrypto.NewKey()}
		b, _ := json.Marshal(proto.LoginRequest{Username: username, Token: tok, DeviceName: device, OS: "test"})
		lr := decode[proto.LoginResponse](t, c.do("POST", "/login", bytes.NewReader(b), map[string]string{proto.HeaderVersion: version}), 200)
		c.session, c.space = lr.Session, lr.Spaces[0].ID
		return c, lr.DeviceID
	}
	erin, erinDev := signIn("erin", "erin-laptop", "17-12-26.01")
	_, frankDev := signIn("frank", "frank-pc", "18-12-26.02")
	erin.upload("a.txt", 0, []byte("hello from erin"), 200)
	erin.upload("b.txt", 0, []byte("second file"), 200)

	// A newer client on the same device reports its version on the next sync.
	resp := erin.do("GET", fmt.Sprintf("/spaces/%d/changes?since=0", erin.space), nil, map[string]string{proto.HeaderVersion: "18-12-26.03"})
	resp.Body.Close()

	// Flush this minute's counters (a cancelled context flushes once and returns).
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	srv.Metrics.Run(cctx, srv.Store)

	hc := adminClient(t, hs)
	if b := getBody(t, hc, hs.URL+"/admin/devices"); !strings.Contains(b, "18-12-26.03") || !strings.Contains(b, "18-12-26.02") {
		t.Errorf("devices page does not show the client versions:\n%s", b)
	}
	if b := getBody(t, hc, hs.URL+"/admin/transfers?q=A.TXT"); !strings.Contains(b, `title="a.txt"`) || strings.Contains(b, `title="b.txt"`) ||
		!strings.Contains(b, `<tr class="up">`) {
		t.Errorf("transfer search for A.TXT should list only the a.txt upload:\n%s", b)
	}
	if b := getBody(t, hc, hs.URL+"/admin/transfers"); !strings.Contains(b, `title="b.txt"`) {
		t.Errorf("transfers page without search misses b.txt")
	}
	if b := getBody(t, hc, hs.URL+"/admin/"); strings.Contains(b, "Show data table") || !strings.Contains(b, "All devices") {
		t.Errorf("dashboard: data tables still there or no device filter")
	}
	if b := getBody(t, hc, fmt.Sprintf("%s/admin/?device=%d", hs.URL, erinDev)); !strings.Contains(b, `<div class="v">erin-laptop</div>`) ||
		!strings.Contains(b, `<div class="v" data-t="Files">2</div>`) {
		t.Errorf("dashboard for erin-laptop does not show the device and its 2 files:\n%s", b)
	}

	type event struct {
		Totals struct{ Files, Uploads int64 } `json:"totals"`
		Series *struct {
			InRate  []float64 `json:"in_rate"`
			Uploads []float64 `json:"uploads"`
			Files   []*int64  `json:"files"`
			Bucket  float64   `json:"bucket_seconds"`
		} `json:"series"`
	}
	// metricsFor reads the first two events of the dashboard stream.
	metricsFor := func(dev int64) (in, uploads float64, files int64) {
		resp, err := hc.Get(fmt.Sprintf("%s/admin/api/stream?range=1h&device=%d", hs.URL, dev))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if ct := resp.Header.Get("Content-Type"); resp.StatusCode != 200 || ct != "text/event-stream" {
			t.Fatalf("stream: status %d, content type %q", resp.StatusCode, ct)
		}
		var evs []event
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(nil, 1<<20)
		for len(evs) < 2 && sc.Scan() {
			if d, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
				var e event
				if err := json.Unmarshal([]byte(d), &e); err != nil {
					t.Fatal(err)
				}
				evs = append(evs, e)
			}
		}
		if len(evs) < 2 || evs[0].Series == nil || evs[1].Totals.Files != evs[0].Totals.Files {
			t.Fatalf("stream events: %+v", evs)
		}
		s := evs[0].Series
		for i := range s.InRate {
			in += s.InRate[i]
			uploads += s.Uploads[i] * s.Bucket / 60 // per-minute rate back to a count
			if s.Files[i] != nil {
				files = *s.Files[i]
			}
		}
		return
	}
	if in, up, files := metricsFor(erinDev); in == 0 || up != 2 || files != 2 {
		t.Errorf("erin-laptop metrics: in %v, uploads %v, files %v; want traffic, 2 uploads, 2 files", in, up, files)
	}
	if in, up, _ := metricsFor(frankDev); in != 0 || up != 0 {
		t.Errorf("frank-pc metrics: in %v, uploads %v; want none", in, up)
	}
	if in, up, _ := metricsFor(0); in == 0 || up != 2 {
		t.Errorf("all-devices metrics: in %v, uploads %v", in, up)
	}
}

func TestPurgeMetrics(t *testing.T) {
	srv, _ := newTestServer(t)
	ctx := context.Background()
	st := srv.Store
	u, _ := st.CreateUser(ctx, "gina", "user", 0)
	dev, err := st.CreateDevice(ctx, u.ID, "gina-pc", "test", "127.0.0.1", "")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Truncate(time.Minute)
	for _, age := range []time.Duration{40 * 24 * time.Hour, 31 * 24 * time.Hour, time.Hour} {
		m := db.MinuteMetrics{TS: now.Add(-age), BytesIn: 100, BytesOut: 10, Requests: 3, Uploads: 2, Downloads: 1}
		if err := st.InsertMetrics(ctx, m); err != nil {
			t.Fatal(err)
		}
		if err := st.InsertDeviceMetrics(ctx, []db.DeviceMinute{{DeviceID: dev, MinuteMetrics: m}}); err != nil {
			t.Fatal(err)
		}
	}
	before, _ := st.Totals(ctx)
	devBefore, _ := st.DeviceTotals(ctx, dev)
	cutoff := time.Now().Add(-db.MetricsRetention)
	for range 2 { // a second purge must not change anything
		if err := st.PurgeMetrics(ctx, cutoff); err != nil {
			t.Fatal(err)
		}
	}
	after, _ := st.Totals(ctx)
	devAfter, _ := st.DeviceTotals(ctx, dev)
	if after.BytesIn != before.BytesIn || after.Uploads != before.Uploads || after.BytesIn != 300 ||
		devAfter.BytesIn != devBefore.BytesIn || devAfter.Downloads != 3 {
		t.Errorf("totals changed: %+v -> %+v, device %+v -> %+v", before, after, devBefore, devAfter)
	}
	for _, table := range []string{"metrics_minute", "device_metrics_minute"} {
		var old, recent int
		st.DB.QueryRow("SELECT COUNT(*) FROM "+table+" WHERE ts > '2000-01-01' AND ts < ?", cutoff.UTC()).Scan(&old)
		st.DB.QueryRow("SELECT COUNT(*) FROM "+table+" WHERE ts >= ?", cutoff.UTC()).Scan(&recent)
		if old != 0 || recent != 1 {
			t.Errorf("%s: %d old rows left, %d recent rows (want 0 and 1)", table, old, recent)
		}
	}
	if rows, _ := st.MetricsSince(ctx, now.Add(-30*24*time.Hour)); len(rows) != 1 {
		t.Errorf("charts see %d rows, want only the recent one", len(rows))
	}
}

// TestRangeTotals checks the dashboard tiles' numbers for a time range:
// traffic within it, and the files and stored bytes at its start.
func TestRangeTotals(t *testing.T) {
	srv, _ := newTestServer(t)
	ctx := context.Background()
	st := srv.Store
	u, _ := st.CreateUser(ctx, "ivy", "user", 0)
	dev, err := st.CreateDevice(ctx, u.ID, "ivy-pc", "test", "127.0.0.1", "")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Truncate(time.Minute)
	for i, age := range []time.Duration{2 * time.Hour, 10 * time.Minute} {
		m := db.MinuteMetrics{TS: now.Add(-age), BytesIn: 100 * int64(i+1), BytesOut: 10, Uploads: 1, Downloads: 2,
			FilesTotal: 5 + int64(i), StoredBytes: 500 + 100*int64(i)}
		if err := st.InsertMetrics(ctx, m); err != nil {
			t.Fatal(err)
		}
		if err := st.InsertDeviceMetrics(ctx, []db.DeviceMinute{{DeviceID: dev, MinuteMetrics: m}}); err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range []int64{0, dev} {
		for _, tc := range []struct {
			since         time.Duration
			in, up        int64
			files, stored int64 // at the range start; -1: none
		}{
			{3 * time.Hour, 300, 2, 5, 500},
			{time.Hour, 200, 1, 6, 600},
			{time.Minute, 0, 0, -1, -1},
		} {
			rt, err := st.RangeTotals(ctx, d, time.Now().Add(-tc.since))
			if err != nil {
				t.Fatal(err)
			}
			if rt.BytesIn != tc.in || rt.Uploads != tc.up || rt.Downloads != 2*tc.up {
				t.Errorf("device %d, since %v: traffic %+v", d, tc.since, rt)
			}
			if (rt.FilesThen == nil) != (tc.files < 0) || rt.FilesThen != nil && *rt.FilesThen != tc.files {
				t.Errorf("device %d, since %v: files then %v, want %d", d, tc.since, rt.FilesThen, tc.files)
			}
			wantStored := tc.stored
			if d != 0 {
				wantStored = -1 // not tracked per device
			}
			if (rt.StoredThen == nil) != (wantStored < 0) || rt.StoredThen != nil && *rt.StoredThen != wantStored {
				t.Errorf("device %d, since %v: stored then %v, want %d", d, tc.since, rt.StoredThen, wantStored)
			}
		}
	}
}

func TestSweepOrphans(t *testing.T) {
	srv, hs := newTestServer(t)
	ctx := context.Background()
	c := login(t, srv, hs, "hank")
	c.key = gcrypto.NewKey()
	e := c.upload("keep.txt", 0, []byte("a real file"), 200)
	vols, err := srv.Store.ListVolumes(ctx)
	if err != nil || len(vols) != 1 {
		t.Fatal(vols, err)
	}
	vol := vols[0].Path
	old := time.Now().Add(-2 * time.Hour)
	put := func(rel string, mtime time.Time) string {
		p := filepath.Join(vol, rel)
		os.MkdirAll(filepath.Dir(p), 0o750)
		os.WriteFile(p, []byte("x"), 0o640)
		os.Chtimes(p, mtime, mtime)
		return p
	}
	blob := func(id string) string { return filepath.Join(id[:2], id[2:4], id) }
	orphanOld := put(blob("aaaa0000000000000000000000000001"), old)
	orphanNew := put(blob("aaaa0000000000000000000000000002"), time.Now()) // an upload about to be committed
	tmpOld := put(filepath.Join("tmp", "x-1.part"), time.Now().Add(-48*time.Hour))
	tmpNew := put(filepath.Join("tmp", "x-2.part"), time.Now())
	other := put("notes.txt", old) // not a blob: left alone

	srv.Storage.SweepOrphans(ctx, time.Hour, 24*time.Hour)
	exists := func(p string) bool { _, err := os.Stat(p); return err == nil }
	for p, want := range map[string]bool{orphanOld: false, orphanNew: true, tmpOld: false, tmpNew: true, other: true} {
		if exists(p) != want {
			t.Errorf("%s exists = %v, want %v", p, exists(p), want)
		}
	}
	// The real file is still there and downloads.
	resp := c.do("GET", fmt.Sprintf("/spaces/%d/files/%d/content", c.space, e.ID), nil, nil)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Errorf("download after sweep: %d", resp.StatusCode)
	}

	// A volume that is mostly unknown to the database is left alone.
	var many []string
	for i := range 30 {
		many = append(many, put(blob(fmt.Sprintf("bbbb%028d", i)), old))
	}
	srv.Storage.SweepOrphans(ctx, time.Hour, 24*time.Hour)
	for _, p := range many {
		if !exists(p) {
			t.Fatalf("%s was deleted from a volume that looks like another server's", p)
		}
	}
}
