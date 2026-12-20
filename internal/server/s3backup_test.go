package server_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"go-clouddrive/internal/server"
	"go-clouddrive/internal/server/backup"
	"go-clouddrive/internal/server/config"
	"go-clouddrive/internal/server/db"
	"go-clouddrive/internal/shared/gcrypto"
)

// s3Backup makes one backup and returns the state it recorded. Snapshots are
// named by the second, so it waits for the next one first.
func s3Backup(t *testing.T, srv *server.Server, cfg *db.S3Backup) backup.State {
	t.Helper()
	time.Sleep(1100 * time.Millisecond)
	ctx := context.Background()
	if err := srv.Store.SaveS3Backup(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if err := srv.S3.Backup(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	got, err := srv.Store.GetS3Backup(ctx)
	if err != nil || !got.LastOK.Valid {
		t.Fatalf("backup not recorded: %+v %v", got, err)
	}
	var st backup.State
	if err := json.Unmarshal([]byte(got.State), &st); err != nil {
		t.Fatal(err)
	}
	return st
}

// TestS3Backup checks that snapshots share files, hold what they need, and
// take unneeded files and old versions with them when they go.
func TestS3Backup(t *testing.T) {
	srv, hs := newTestServer(t)
	s3 := newFakeS3(t)
	ctx := context.Background()
	c := login(t, srv, hs, "bob")
	c.key = gcrypto.NewKey()
	a := c.upload("a.txt", 0, []byte("first"), 200)
	c.upload("b.txt", 0, []byte("second"), 200)
	cfg := &db.S3Backup{Enabled: true, Endpoint: s3.URL, Region: "x", Bucket: "bkt", Folder: "srv1",
		AccessKey: "goodkey", SecretKey: "top-secret", Keep: 2}

	// Someone else's data in the bucket must survive, also below the folder.
	for _, k := range []string{"volumes/1/aa/bb/" + strings.Repeat("a", 32), "srv1/notes.txt", "srv10/volumes/1/aa/bb/" + strings.Repeat("b", 32)} {
		s3.mu.Lock()
		s3.add(k, fakeVersion{data: []byte("mine")})
		s3.mu.Unlock()
	}

	st := s3Backup(t, srv, cfg)
	if n := len(s3.keys("srv1/volumes/")); n != 2 || len(st.Snapshots) != 1 || st.Snapshots[0].Files != 2 {
		t.Fatalf("after the first backup: %d files, state %+v", n, st)
	}

	// A new version of a file adds one file; the old one is still needed.
	puts := len(s3.puts)
	c.upload("a.txt", a.Version, []byte("first, changed"), 200)
	st = s3Backup(t, srv, cfg)
	if got := s3.puts[puts:]; len(got) != 3 {
		t.Fatalf("second backup uploaded %v, want one file, the list and the database", got)
	}
	if n := len(s3.keys("srv1/volumes/")); n != 3 || len(st.Snapshots) != 2 {
		t.Fatalf("after the second backup: %d files, state %+v", n, st)
	}

	// Expire the old version. Once both snapshots that need it are gone, so
	// is its file.
	if _, err := srv.Store.PurgeVersions(ctx, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	s3Backup(t, srv, cfg)
	if n := len(s3.keys("srv1/volumes/")); n != 3 {
		t.Fatalf("a file that a kept snapshot needs was removed: %d files", n)
	}
	st = s3Backup(t, srv, cfg)
	if n := len(s3.keys("srv1/volumes/")); n != 2 || len(st.Snapshots) != 2 || len(s3.keys("srv1/snapshots/")) != 4 {
		t.Fatalf("after expiry: %d files, snapshots %v", n, s3.keys("srv1/snapshots/"))
	}
	for k, vs := range s3.objects {
		if len(vs) != 1 || vs[0].hidden {
			t.Errorf("%s: old versions left behind, which take up space: %d", k, len(vs))
		}
	}
	if n := len(s3.keys("")); n != 2+4+3 {
		t.Errorf("other data in the bucket changed: %v", s3.keys(""))
	}

	// Damaged and missing files are reported, not backed up. The rest is.
	c.upload("c.txt", 0, []byte("to be damaged"), 200)
	c.upload("d.txt", 0, []byte("to be lost"), 200)
	vols, _ := srv.Store.ListVolumes(ctx)
	onDisk := func(p string) string {
		return filepath.Join(vols[0].Path, strings.TrimPrefix(blobKeyOf(t, srv, p), "gocd-test/volumes/1/"))
	}
	if err := errors.Join(os.WriteFile(onDisk("c.txt"), []byte("garbage"), 0o600), os.Remove(onDisk("d.txt"))); err != nil {
		t.Fatal(err)
	}
	if st = s3Backup(t, srv, cfg); st.Missing != 2 || st.Snapshots[0].Files != 2 {
		t.Fatalf("with two damaged files: %+v", st)
	}

	// A failed backup removes nothing that the kept snapshot needs, and what
	// it did upload is not sent again.
	c.upload("e.txt", 0, []byte("new"), 200)
	s3.fail = func(k string) bool { return strings.HasSuffix(k, "/db.sql.gz") }
	time.Sleep(1100 * time.Millisecond)
	if err := srv.S3.Backup(ctx, cfg); err == nil || !strings.Contains(err.Error(), "read and write access") {
		t.Fatalf("failed backup: %v", err)
	}
	s3.fail = nil
	puts = len(s3.puts)
	if st = s3Backup(t, srv, cfg); len(s3.puts)-puts != 2 || st.Snapshots[0].Files != 3 {
		t.Fatalf("after a failed backup uploaded %v, state %+v", s3.puts[puts:], st)
	}

	// The limit stops a backup before it uploads anything.
	cfg.LimitGB = 0.000001
	puts = len(s3.puts)
	if err := srv.S3.Backup(ctx, cfg); err == nil || !strings.Contains(err.Error(), "limit") || len(s3.puts) != puts {
		t.Fatalf("over the limit: %v", err)
	}

	// The newest snapshot restores: its database, and every file that
	// database refers to. The key to the bucket is not in it.
	snap := "srv1/snapshots/" + st.Snapshots[0].Name + "/"
	zr, err := gzip.NewReader(bytes.NewReader(s3.get(snap + "db.sql.gz")))
	if err != nil {
		t.Fatal(err)
	}
	dump, _ := io.ReadAll(zr)
	if bytes.Contains(dump, []byte(hex.EncodeToString([]byte("top-secret")))) || bytes.Contains(dump, []byte("top-secret")) {
		t.Error("the secret key is in the database dump")
	}
	rdb := restoreDump(t, srv, dump)
	rows, err := rdb.Query(`SELECT volume_id, id, cipher_sha256 FROM blobs WHERE deleted_at IS NULL`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	ok := 0
	for rows.Next() {
		var vol, id, sha string
		rows.Scan(&vol, &id, &sha)
		sum := sha256.Sum256(s3.get("srv1/volumes/" + vol + "/" + id[:2] + "/" + id[2:4] + "/" + id))
		if hex.EncodeToString(sum[:]) == sha {
			ok++
		}
	}
	if ok != 3 {
		t.Errorf("%d intact files in the snapshot, want 3", ok)
	}
}

// restoreDump loads a database dump into a new database.
func restoreDump(t *testing.T, srv *server.Server, dump []byte) *sql.DB {
	t.Helper()
	cfg, err := config.Load(envFileForTest())
	if err != nil {
		t.Fatal(err)
	}
	var name string
	srv.Store.DB.QueryRow("SELECT DATABASE()").Scan(&name)
	name += "_restore"
	root, err := sql.Open("mysql", cfg.DSN(""))
	if err != nil {
		t.Fatal(err)
	}
	root.Exec("DROP DATABASE IF EXISTS `" + name + "`")
	if _, err := root.Exec("CREATE DATABASE `" + name + "` CHARACTER SET utf8mb4 COLLATE utf8mb4_bin"); err != nil {
		t.Fatal(err)
	}
	rdb, err := sql.Open("mysql", cfg.DSN(name))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		rdb.Close()
		root.Exec("DROP DATABASE IF EXISTS `" + name + "`")
		root.Close()
	})
	if _, err := rdb.Exec(string(dump)); err != nil {
		t.Fatalf("restore: %v", err)
	}
	return rdb
}

// TestBackupsPage covers the settings form and the scheduler.
func TestBackupsPage(t *testing.T) {
	srv, hs := newTestServer(t)
	s3 := newFakeS3(t)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	c := login(t, srv, hs, "bob")
	c.key = gcrypto.NewKey()
	c.upload("a.txt", 0, []byte("first"), 200)

	hc := adminClient(t, hs)
	page := getBody(t, hc, hs.URL+"/admin/backups")
	if !strings.Contains(page, `value="b2" selected`) || !strings.Contains(page, `name="limit_gb" type="number" min="0" step="any" required value="10"`) {
		t.Error("Backblaze with a 10 GB limit is not the default")
	}
	csrf := regexp.MustCompile(`name="csrf" value="([^"]+)"`).FindStringSubmatch(page)[1]
	form := url.Values{"csrf": {csrf}, "provider": {"other"}, "endpoint": {s3.URL}, "bucket": {"bkt"}, "folder": {"srv1"},
		"access_key": {"goodkey"}, "secret_key": {"top-secret"}, "keep": {"3"}, "limit_gb": {"10"}, "enabled": {"on"}}
	post := func(path string, change ...string) string {
		t.Helper()
		f := url.Values{}
		for k, v := range form {
			f[k] = v
		}
		for i := 0; i < len(change); i += 2 {
			f.Set(change[i], change[i+1])
		}
		resp, err := hc.PostForm(hs.URL+path, f)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status %d: %s", resp.StatusCode, b)
		}
		if strings.Contains(string(b), "top-secret") || strings.Contains(resp.Request.URL.String(), "top-secret") {
			t.Error("the page shows the secret key")
		}
		return string(b)
	}
	for _, bad := range [][]string{
		{"not a Backblaze endpoint", "provider", "b2"},
		{"key ID or secret key is wrong", "access_key", "badkey"},
		{"enter the secret key", "secret_key", ""},
		{"the folder needs a name", "folder", ""},
		{"invalid bucket name", "bucket", "a/b"},
		{"invalid endpoint", "endpoint", "https://x.example.com/bucket"},
		{"invalid storage limit", "limit_gb", "NaN"},
		{"between 1 and 365", "keep", "0"},
	} {
		body := post("/admin/backups/s3", bad[1:]...)
		if !strings.Contains(body, "Not saved: ") || !strings.Contains(body, bad[0]) {
			t.Errorf("%v was not refused as expected", bad)
		}
	}
	if got, _ := srv.Store.GetS3Backup(ctx); got != nil {
		t.Fatalf("refused settings were saved: %+v", got)
	}
	if body := post("/admin/backups/s3"); !strings.Contains(body, "the bucket works") {
		t.Fatalf("not saved: %s", body)
	}
	if ks := s3.keys(""); len(ks) != 0 || len(s3.objects) != 0 {
		t.Errorf("the connection test left %v", s3.objects)
	}

	go srv.S3.Run(ctx)
	post("/admin/backups/s3/run")
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		if st := srv.S3.Status(); !st.Running {
			if st.Err != "" {
				t.Fatal(st.Err)
			}
			break
		}
		if time.Now().After(end) {
			t.Fatal("the backup did not finish")
		}
	}
	if page = getBody(t, hc, hs.URL+"/admin/backups"); !strings.Contains(page, "up to date") || !strings.Contains(page, ".sql.gz") && !strings.Contains(page, "Snapshot") {
		t.Errorf("the page does not show the backup: %s", page)
	}

	// Keeping the secret, changing a setting: the last backup still counts.
	// Another folder starts over.
	post("/admin/backups/s3", "secret_key", "", "keep", "5")
	got, _ := srv.Store.GetS3Backup(ctx)
	if got.SecretKey != "top-secret" || got.Keep != 5 || !got.LastOK.Valid {
		t.Errorf("after changing a setting: %+v", got)
	}
	post("/admin/backups/s3", "folder", "srv2")
	if got, _ = srv.Store.GetS3Backup(ctx); got.Folder != "srv2" || got.LastOK.Valid || got.State != "" {
		t.Errorf("after changing the folder: %+v", got)
	}
	// Turning it off works even if the storage is unreachable.
	s3.Close()
	form.Del("enabled")
	if body := post("/admin/backups/s3", "folder", "srv2"); !strings.Contains(body, "turned off") {
		t.Error("cannot turn the backup off")
	}
}

// TestS3LargeFile checks a file that is sent in parts, and that deleting
// frees its space. Set GOCD_TEST_S3 to "ENDPOINT BUCKET KEY_ID SECRET" to run
// it against real storage, for example a Backblaze test bucket. It uses, and
// empties, the folder gocd-test.
func TestS3LargeFile(t *testing.T) {
	v := strings.Fields(os.Getenv("GOCD_TEST_S3"))
	real := len(v) == 4
	if !real {
		v = []string{newFakeS3(t).URL, "bkt", "goodkey", "secret"}
	}
	srv, hs := newTestServer(t)
	ctx := context.Background()
	u, err := url.Parse(v[0])
	if err != nil || u.Host == "" {
		t.Fatal("the endpoint must be a URL")
	}
	region := "us-east-1"
	if p := strings.Split(u.Host, "."); p[0] == "s3" && len(p) > 3 {
		region = p[1]
	}
	cfg := &db.S3Backup{Enabled: true, Endpoint: v[0], Region: region, Bucket: v[1], Folder: "gocd-test", AccessKey: v[2], SecretKey: v[3], Keep: 1}
	mc, err := minio.New(u.Host, &minio.Options{Creds: credentials.NewStaticV4(v[2], v[3], ""), Secure: u.Scheme == "https", Region: region})
	if err != nil {
		t.Fatal(err)
	}
	stored := func() (n, size int64) {
		for o := range mc.ListObjects(ctx, v[1], minio.ListObjectsOptions{Prefix: "gocd-test/", Recursive: true, WithVersions: true}) {
			if o.Err != nil {
				t.Fatal(o.Err)
			}
			n, size = n+1, size+o.Size
		}
		return n, size
	}
	defer func() {
		for o := range mc.ListObjects(ctx, v[1], minio.ListObjectsOptions{Prefix: "gocd-test/", Recursive: true, WithVersions: true}) {
			mc.RemoveObject(ctx, v[1], o.Key, minio.RemoveObjectOptions{VersionID: o.VersionID})
		}
	}()

	if err := backup.Check(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	bad := *cfg
	bad.SecretKey += "x"
	if err := backup.Check(ctx, &bad); real && (err == nil || !strings.Contains(err.Error(), "secret key is wrong")) {
		t.Errorf("with a wrong secret key: %v", err)
	}
	if n, _ := stored(); n != 0 {
		t.Fatalf("the connection test left %d versions", n)
	}

	c := login(t, srv, hs, "bob")
	c.key = gcrypto.NewKey()
	big := make([]byte, 40<<20) // sent in parts
	rand.Read(big)
	e := c.upload("big.bin", 0, big, 200)
	c.upload("empty.txt", 0, nil, 200)
	s3Backup(t, srv, cfg)
	o, err := mc.GetObject(ctx, v[1], blobKeyOf(t, srv, "big.bin"), minio.GetObjectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.New()
	if _, err := io.Copy(h, o); err != nil {
		t.Fatal(err)
	}
	if hex.EncodeToString(h.Sum(nil)) != e.CipherSHA256 {
		t.Error("the large file differs in the bucket")
	}

	// With the file deleted for good, its 40 MB must really be gone.
	decode[any](t, c.do("DELETE", fmt.Sprintf("/spaces/%d/files?path=big.bin", c.space), nil, nil), 200)
	if _, err := srv.Store.PurgeVersions(ctx, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	st := s3Backup(t, srv, cfg)
	if n, size := stored(); n != 3 || size > 1<<20 || st.Stored != size {
		t.Errorf("stored after deleting: %d versions, %d bytes, state %+v", n, size, st)
	}
}

func blobKeyOf(t *testing.T, srv *server.Server, path string) string {
	t.Helper()
	var id, vol string
	if err := srv.Store.DB.QueryRow(`SELECT b.id, b.volume_id FROM files f JOIN blobs b ON b.id=f.blob_id WHERE f.path=?`, path).Scan(&id, &vol); err != nil {
		t.Fatal(err)
	}
	return "gocd-test/volumes/" + vol + "/" + id[:2] + "/" + id[2:4] + "/" + id
}
