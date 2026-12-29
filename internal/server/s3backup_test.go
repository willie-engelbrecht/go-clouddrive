package server_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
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
	"go-clouddrive/internal/server/backup/s3test"
	"go-clouddrive/internal/server/db"
	"go-clouddrive/internal/shared/gcrypto"
	"go-clouddrive/internal/shared/proto"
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
	if err := srv.S3.Backup(ctx, cfg, false); err != nil {
		t.Fatal(err)
	}
	got, err := srv.Store.GetS3Backup(ctx)
	if err != nil || !got.LastOK.Valid {
		t.Fatalf("backup not recorded: %+v %v", got, err)
	}
	cfg.State = got.State // as the server reads it before each backup
	var st backup.State
	if err := json.Unmarshal([]byte(got.State), &st); err != nil {
		t.Fatal(err)
	}
	return st
}

// eachSecond makes every snapshot a day of its own, to test what is kept.
func eachSecond(t time.Time) string { return t.Format(time.DateTime) }

// decrypted returns what is stored at key, decrypted with the backup key.
func decrypted(t *testing.T, s3 *s3test.Fake, key string, backupKey string) []byte {
	t.Helper()
	r, err := gcrypto.NewDecryptReader(bytes.NewReader(s3.Get(key)), gcrypto.BackupCipherKey(backupKey))
	if err != nil {
		t.Fatalf("%s: %v", key, err)
	}
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("%s: %v", key, err)
	}
	return b
}

func newS3Config(s3 *s3test.Fake) *db.S3Backup {
	return &db.S3Backup{Enabled: true, Schedule: "daily", Endpoint: s3.URL, Region: "x", Bucket: "bkt", Folder: "srv1",
		AccessKey: "goodkey", SecretKey: "top-secret", BackupKey: gcrypto.NewBackupKey(), Keep: 2}
}

// TestS3Backup checks that snapshots share files, hold what they need, are
// encrypted, and take unneeded files and old versions with them when they go.
func TestS3Backup(t *testing.T) {
	srv, hs := newTestServer(t)
	srv.S3.DayOf = eachSecond
	s3 := s3test.New(t)
	ctx := context.Background()
	c := login(t, srv, hs, "bob")
	c.key = gcrypto.NewKey()
	a := c.upload("a.txt", 0, []byte("first"), 200)
	c.upload("b.txt", 0, []byte("second"), 200)
	cfg := newS3Config(s3)

	// Someone else's data in the bucket must survive, also below the folder.
	// Backups from before encryption go once there is an encrypted one.
	blobName := "1/aa/bb/" + strings.Repeat("a", 32)
	s3.Mu.Lock()
	for _, k := range []string{"volumes/" + blobName, "srv1/notes.txt", "srv10/volumes/" + blobName,
		"srv1/volumes/" + blobName, "srv1/snapshots/20260101-000000/db.sql.gz"} {
		s3.Add(k, s3test.Version{Data: []byte("mine")})
	}
	s3.Mu.Unlock()

	st := s3Backup(t, srv, cfg)
	if n := len(s3.Keys("srv1/files/")); n != 2 || len(st.Snapshots) != 1 || st.Snapshots[0].Files != 2 {
		t.Fatalf("after the first backup: %d files, state %+v", n, st)
	}
	var size int64
	for _, k := range s3.Keys("srv1/files/") {
		size += int64(len(s3.Get(k)))
	}
	if sn := st.Snapshots[0]; sn.Size != size || sn.Took <= 0 {
		t.Errorf("first snapshot: size %d (want %d, its files), took %v", sn.Size, size, sn.Took)
	}
	first := st.Snapshots[0]
	if got := s3.Keys("srv1/volumes/"); len(got) != 0 || len(s3.Keys("srv1/snapshots/20260101")) != 0 {
		t.Errorf("unencrypted backups were kept: %v", s3.Keys("srv1/"))
	}
	// Everything is encrypted with the backup key.
	key := blobKeyOf(t, srv, "a.txt", "srv1")
	on := filepath.Join(volPath(t, srv), strings.TrimPrefix(key, "srv1/files/1/"))
	stored, _ := os.ReadFile(on)
	if bytes.Contains(s3.Get(key), stored[:40]) || !bytes.Equal(decrypted(t, s3, key, cfg.BackupKey), stored) {
		t.Error("a file is not encrypted with the backup key")
	}
	snap := "srv1/snapshots/" + st.Snapshots[0].Name + "/"
	if bytes.Contains(s3.Get(snap+"database.enc"), []byte("INSERT")) {
		t.Error("the database is not encrypted")
	}

	// Another key cannot use the folder.
	other := *cfg
	other.BackupKey = gcrypto.NewBackupKey()
	if err := srv.S3.Backup(ctx, &other, true); !errors.Is(err, backup.ErrOtherKey) {
		t.Fatalf("with another key: %v", err)
	}
	if err := backup.Check(ctx, &other); !errors.Is(err, backup.ErrOtherKey) {
		t.Fatalf("checking another key: %v", err)
	}
	srv.S3.Reset()

	// A new version of a file adds one file; the old one is still needed.
	puts := len(s3.Puts)
	c.upload("a.txt", a.Version, []byte("first, changed"), 200)
	st = s3Backup(t, srv, cfg)
	if got := s3.Puts[puts:]; len(got) != 3 {
		t.Fatalf("second backup uploaded %v, want one file, the list and the database", got)
	}
	if n := len(s3.Keys("srv1/files/")); n != 3 || len(st.Snapshots) != 2 {
		t.Fatalf("after the second backup: %d files, state %+v", n, st)
	}
	if st.Snapshots[1] != first || st.Snapshots[0].Took <= 0 {
		t.Errorf("after the second backup, the first snapshot is %+v, was %+v; the second took %v", st.Snapshots[1], first, st.Snapshots[0].Took)
	}

	// Expire the old version. Once both snapshots that need it are gone, so
	// is its file.
	if _, err := srv.Store.PurgeVersions(ctx, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	s3Backup(t, srv, cfg)
	if n := len(s3.Keys("srv1/files/")); n != 3 {
		t.Fatalf("a file that a kept snapshot needs was removed: %d files", n)
	}
	srv.S3.Reset() // list the bucket again, rather than trusting the last backup
	st = s3Backup(t, srv, cfg)
	if n := len(s3.Keys("srv1/files/")); n != 2 || len(st.Snapshots) != 2 || len(s3.Keys("srv1/snapshots/")) != 4 {
		t.Fatalf("after expiry: %d files, snapshots %v", n, s3.Keys("srv1/snapshots/"))
	}
	for k, vs := range s3.Objects {
		if len(vs) != 1 || vs[0].Hidden {
			t.Errorf("%s: old versions left behind, which take up space: %d", k, len(vs))
		}
	}
	if n := len(s3.Keys("")); n != 2+1+4+3 {
		t.Errorf("other data in the bucket changed: %v", s3.Keys(""))
	}

	// All on one day: the newest Keep (2) stay.
	srv.S3.DayOf = nil
	st = s3Backup(t, srv, cfg)
	if len(st.Snapshots) != 2 || len(s3.Keys("srv1/snapshots/")) != 4 {
		t.Fatalf("snapshots of one day: %+v", st.Snapshots)
	}
	srv.S3.DayOf = eachSecond

	// Damaged and missing files are reported, not backed up. The rest is.
	c.upload("c.txt", 0, []byte("to be damaged"), 200)
	c.upload("d.txt", 0, []byte("to be lost"), 200)
	onDisk := func(p string) string {
		return filepath.Join(volPath(t, srv), strings.TrimPrefix(blobKeyOf(t, srv, p, "srv1"), "srv1/files/1/"))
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
	s3.Fail = func(k string) bool { return strings.HasSuffix(k, "/database.enc") }
	time.Sleep(1100 * time.Millisecond)
	if err := srv.S3.Backup(ctx, cfg, false); err == nil || !strings.Contains(err.Error(), "read and write access") {
		t.Fatalf("failed backup: %v", err)
	}
	s3.Fail = nil
	puts = len(s3.Puts)
	if st = s3Backup(t, srv, cfg); len(s3.Puts)-puts != 2 || st.Snapshots[0].Files != 3 {
		t.Fatalf("after a failed backup uploaded %v, state %+v", s3.Puts[puts:], st)
	}

	// Backblaze sometimes answers "internal incident" (500). Such uploads are
	// tried again, and the backup succeeds.
	c.upload("f.txt", 0, []byte("flaky"), 200)
	incidents := map[string]bool{}
	s3.Incident = func(k string) bool {
		first := !incidents[k]
		incidents[k] = true
		return first
	}
	time.Sleep(1100 * time.Millisecond)
	st = s3Backup(t, srv, cfg)
	s3.Incident = nil
	if len(incidents) != 3 || st.Snapshots[0].Files != 4 {
		t.Fatalf("after internal incidents on %v: %+v", incidents, st)
	}

	// The limit stops a backup before it uploads anything.
	cfg.LimitGB = 0.000001
	puts = len(s3.Puts)
	if err := srv.S3.Backup(ctx, cfg, false); err == nil || !strings.Contains(err.Error(), "limit") || len(s3.Puts) != puts {
		t.Fatalf("over the limit: %v", err)
	}
	cfg.LimitGB = 0

	// The key to the bucket is not in the database backup.
	snap = "srv1/snapshots/" + st.Snapshots[0].Name + "/"
	zr, err := gzip.NewReader(bytes.NewReader(decrypted(t, s3, snap+"database.enc", cfg.BackupKey)))
	if err != nil {
		t.Fatal(err)
	}
	dump, _ := io.ReadAll(zr)
	if !bytes.Contains(dump, []byte("INSERT INTO `files`")) || bytes.Contains(dump, []byte(hex.EncodeToString([]byte("top-secret")))) ||
		bytes.Contains(dump, []byte(hex.EncodeToString([]byte(cfg.BackupKey)))) {
		t.Error("the database backup is incomplete, or has the keys of the cloud backup")
	}
}

// TestS3BackupPerUser checks that the cloud backup leaves out the files of
// users who have it turned off, and of the shared folders they own.
func TestS3BackupPerUser(t *testing.T) {
	srv, hs := newTestServer(t)
	srv.S3.DayOf = eachSecond
	s3 := s3test.New(t)
	ctx := context.Background()
	bob := login(t, srv, hs, "bob")
	carol := login(t, srv, hs, "carol")
	bob.key, carol.key = gcrypto.NewKey(), gcrypto.NewKey()
	bob.upload("bob.txt", 0, []byte("bob's"), 200)
	carol.upload("carol.txt", 0, []byte("carol's"), 200)
	cu, err := srv.Store.GetUserByName(ctx, "carol")
	if err != nil || !cu.CloudBackup {
		t.Fatalf("a new user is not backed up: %+v %v", cu, err)
	}
	sp, err := srv.Store.CreateShare(ctx, cu.ID, proto.CreateShareRequest{Name: "Carol's", WrappedKey: []byte("k"), Recovery: []byte("r")})
	if err != nil {
		t.Fatal(err)
	}
	home := carol.space
	carol.space = sp.ID
	carol.upload("shared.txt", 0, []byte("shared"), 200)
	carol.space = home
	setBackup := func(on bool) {
		t.Helper()
		if err := srv.Store.UpdateUser(ctx, cu.ID, cu.Role, false, false, on, 0); err != nil {
			t.Fatal(err)
		}
	}

	setBackup(false)
	cfg := newS3Config(s3)
	st := s3Backup(t, srv, cfg)
	if got := s3.Keys("srv1/files/"); len(got) != 1 || got[0] != blobKeyOf(t, srv, "bob.txt", "srv1") || st.Snapshots[0].Files != 1 {
		t.Fatalf("with carol left out, the bucket has %v, state %+v", got, st)
	}

	// Turned on again, the next backup adds her files and her shared folder.
	setBackup(true)
	if st = s3Backup(t, srv, cfg); len(s3.Keys("srv1/files/")) != 3 || st.Snapshots[0].Files != 3 {
		t.Fatalf("with carol back: %v, state %+v", s3.Keys("srv1/files/"), st)
	}

	// Turned off, her files go once no kept snapshot (2) needs them.
	setBackup(false)
	s3Backup(t, srv, cfg)
	if n := len(s3.Keys("srv1/files/")); n != 3 {
		t.Fatalf("files a kept snapshot needs were removed: %d left", n)
	}
	if st = s3Backup(t, srv, cfg); len(s3.Keys("srv1/files/")) != 1 || st.Snapshots[0].Files != 1 {
		t.Fatalf("after two backups without carol: %v, state %+v", s3.Keys("srv1/files/"), st)
	}
}

func volPath(t *testing.T, srv *server.Server) string {
	vols, err := srv.Store.ListVolumes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return vols[0].Path
}

// download returns the decrypted content of a live file.
func (c *client) download(p string) []byte {
	c.t.Helper()
	e, ok := live(c.changes(0).Entries)[p]
	if !ok {
		c.t.Fatalf("%s is not there", p)
	}
	resp := c.do("GET", fmt.Sprintf("/spaces/%d/files/%d/content", c.space, e.ID), nil, nil)
	defer resp.Body.Close()
	r, err := gcrypto.NewDecryptReader(resp.Body, c.key)
	if err != nil {
		c.t.Fatal(err)
	}
	b, err := io.ReadAll(r)
	if err != nil {
		c.t.Fatalf("%s: %v", p, err)
	}
	return b
}

// waitRestore runs a restore and returns its message.
func waitRestore(t *testing.T, srv *server.Server, fn func(context.Context) (string, error)) string {
	t.Helper()
	if err := srv.S3.Start(fn); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(30 * time.Second); srv.S3.Status().Job != ""; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the restore did not finish")
		}
	}
	st := srv.S3.Status()
	if st.RestoreErr {
		t.Fatal(st.RestoreMsg)
	}
	return st.RestoreMsg
}

// TestS3Restore restores files into a folder, files missing from a volume,
// and a whole server into a new one.
func TestS3Restore(t *testing.T) {
	srv, hs := newTestServer(t)
	s3 := s3test.New(t)
	ctx := context.Background()
	c := login(t, srv, hs, "bob")
	c.key = gcrypto.NewKey()
	plain := map[string][]byte{"a.txt": []byte("alpha"), "Docs/b.txt": []byte("beta"), "Docs/Deep/c.txt": bytes.Repeat([]byte("gamma"), 300000)}
	ents := map[string]proto.FileEntry{}
	for p, b := range plain {
		ents[p] = c.upload(p, 0, b, 200)
	}
	cfg := newS3Config(s3)
	snap := s3Backup(t, srv, cfg).Snapshots[0].Name

	// Changed and deleted after the backup.
	c.upload("a.txt", ents["a.txt"].Version, []byte("changed"), 200)
	decode[any](t, c.do("DELETE", fmt.Sprintf("/spaces/%d/files?path=Docs", c.space), nil, nil), 200)

	folder := backup.RestoreFolder(time.Now())
	msg := waitRestore(t, srv, func(ctx context.Context) (string, error) { return srv.S3.RestoreFiles(ctx, cfg, snap, c.space, "") })
	if !strings.Contains(msg, "Restored 3 files") {
		t.Errorf("restore says: %s", msg)
	}
	for p, b := range plain {
		if got := c.download(folder + "/" + p); !bytes.Equal(got, b) {
			t.Errorf("%s restored as %.20q", p, got)
		}
	}
	if got := c.download("a.txt"); string(got) != "changed" {
		t.Errorf("a.txt itself changed: %q", got)
	}
	// A snapshot that is gone says so.
	if _, err := srv.S3.RestoreFiles(ctx, cfg, "20000101-000000", c.space, ""); err == nil || !strings.Contains(err.Error(), "no longer in the bucket") {
		t.Errorf("a missing snapshot: %v", err)
	}
	// Again, only a folder: a new restore folder.
	msg = waitRestore(t, srv, func(ctx context.Context) (string, error) {
		return srv.S3.RestoreFiles(ctx, cfg, snap, c.space, "Docs/Deep")
	})
	if got := c.download(folder + " (2)/Docs/Deep/c.txt"); !strings.Contains(msg, "Restored 1 files") || !bytes.Equal(got, plain["Docs/Deep/c.txt"]) {
		t.Errorf("restore of a folder: %s", msg)
	}

	// A lost file on a volume comes back.
	lost := filepath.Join(volPath(t, srv), strings.TrimPrefix(blobKeyOf(t, srv, "a.txt", "srv1"), "srv1/files/1/"))
	s3Backup(t, srv, cfg) // the changed a.txt
	snap2, _ := srv.S3.Snapshots(ctx, cfg)
	want, _ := os.ReadFile(lost)
	os.Remove(lost)
	msg = waitRestore(t, srv, func(ctx context.Context) (string, error) { return srv.S3.RestoreMissing(ctx, cfg, snap2[0].Name) })
	if got, _ := os.ReadFile(lost); !bytes.Equal(got, want) || !strings.Contains(msg, "Fetched 1 of") {
		t.Errorf("missing file: %s", msg)
	}

	// The whole server, into a new one. It does not back up its empty self
	// over the backups first.
	srv2, hs2 := newTestServerDB(t, "_srv2")
	if err := srv2.S3.Backup(ctx, cfg, false); err == nil || !strings.Contains(err.Error(), "restore a snapshot first") {
		t.Fatalf("an empty server backed up over the backups: %v", err)
	}
	if _, err := srv.S3.RestoreServer(ctx, cfg, snap); err == nil {
		t.Error("a server with files was replaced")
	}
	msg = waitRestore(t, srv2, func(ctx context.Context) (string, error) { return srv2.S3.RestoreServer(ctx, cfg, snap2[0].Name) })
	if !strings.Contains(msg, "The server is restored") {
		t.Errorf("whole restore: %s", msg)
	}
	if got, _ := srv2.Store.GetS3Backup(ctx); got == nil || got.BackupKey != cfg.BackupKey {
		t.Error("the cloud backup settings are gone after the restore")
	}
	c2 := login(t, srv2, hs2, "bob")
	c2.key = c.key
	if got := c2.download("a.txt"); string(got) != "changed" {
		t.Errorf("a.txt on the restored server: %q", got)
	}
	if got := c2.download(folder + "/Docs/Deep/c.txt"); !bytes.Equal(got, plain["Docs/Deep/c.txt"]) {
		t.Error("a restored file differs on the restored server")
	}
	if _, err := srv2.Store.CheckPassword(ctx, "admin", "adminpass123"); err != nil {
		t.Errorf("the administrator of the restored server cannot sign in: %v", err)
	}
	if err := srv2.S3.Backup(ctx, cfg, false); err != nil {
		t.Errorf("the restored server does not go on backing up: %v", err)
	}
}

// TestS3RestoreCopy restores a vault as a new one, while it exists and after
// it is deleted, and a deleted shared folder as a new one. The server copies their keys as they
// are: a vault opens with the password it has now, or had when it was deleted.
func TestS3RestoreCopy(t *testing.T) {
	srv, hs := newTestServer(t)
	s3 := s3test.New(t)
	ctx := context.Background()
	bob := login(t, srv, hs, "bob")
	carol := login(t, srv, hs, "carol")
	dave := login(t, srv, hs, "dave")
	bob.key = gcrypto.NewKey()
	uid := func(c *client) int64 {
		var id int64
		srv.Store.DB.QueryRow(`SELECT user_id FROM space_members WHERE space_id=?`, c.space).Scan(&id)
		return id
	}
	share := func(name string, vault bool) int64 {
		sp, err := srv.Store.CreateShare(ctx, uid(bob), proto.CreateShareRequest{Name: name, Vault: vault, WrappedKey: []byte(name + "-key-1"), Recovery: []byte(name + "-recovery")})
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range []*client{carol, dave} {
			srv.Store.DB.Exec(`INSERT INTO space_members(space_id, user_id, role) VALUES (?,?,'editor')`, sp.ID, uid(c))
			srv.Store.DB.Exec(`INSERT INTO space_keys(space_id, user_id, version, wrapped_key, sealed) VALUES (?,?,1,?,1)`, sp.ID, uid(c), name+"-for-member")
		}
		return sp.ID
	}
	vault, team := share("Secret", true), share("Team", false)
	plain := map[string][]byte{"ZW5jcnlwdGVk/bmFtZQ": []byte("vault file"), "x/y": bytes.Repeat([]byte("v"), 200000)}
	for _, sp := range []int64{vault, team} {
		bob.space = sp
		for p, b := range plain {
			bob.upload(p, 0, b, 200)
		}
	}
	cfg := newS3Config(s3)
	snap := s3Backup(t, srv, cfg).Snapshots[0].Name

	// The vault gets a new password, dave leaves, erin joins.
	srv.Store.DB.Exec(`UPDATE space_keys SET wrapped_key='Secret-key-2' WHERE space_id=? AND user_id=?`, vault, uid(bob))
	srv.Store.DB.Exec(`DELETE FROM space_members WHERE space_id=? AND user_id=?`, vault, uid(dave))
	srv.Store.DB.Exec(`DELETE FROM space_keys WHERE space_id=? AND user_id=?`, vault, uid(dave))
	erin := login(t, srv, hs, "erin")
	srv.Store.DB.Exec(`INSERT INTO space_members(space_id, user_id, role) VALUES (?,?,'viewer')`, vault, uid(erin))
	srv.Store.DB.Exec(`INSERT INTO space_keys(space_id, user_id, version, wrapped_key, sealed) VALUES (?,?,1,'Secret-for-erin',1)`, vault, uid(erin))

	choices, err := srv.S3.SnapshotSpaces(ctx, cfg, snap)
	if err != nil {
		t.Fatal(err)
	}
	for _, ch := range choices {
		if ch.ID == vault && (!ch.Vault || !ch.OK || !strings.Contains(ch.How, "restored")) {
			t.Errorf("the vault is offered as %+v", ch)
		}
	}
	if _, err := srv.S3.RestoreFiles(ctx, cfg, snap, vault, "x"); err == nil || !strings.Contains(err.Error(), "vault") {
		t.Errorf("a folder of a vault was restored: %v", err)
	}

	// keysOf returns who can open a space, and with what.
	keysOf := func(sp int64) map[string]string {
		out := map[string]string{}
		rows, _ := srv.Store.DB.Query(`SELECT u.username, k.wrapped_key, k.version, k.sealed, COALESCE(m.vault_recovery,'') FROM space_keys k
			JOIN users u ON u.id=k.user_id JOIN space_members m ON m.space_id=k.space_id AND m.user_id=k.user_id WHERE k.space_id=?`, sp)
		defer rows.Close()
		for rows.Next() {
			var name, key, rec string
			var v, sealed int
			rows.Scan(&name, &key, &v, &sealed, &rec)
			out[name] = fmt.Sprintf("%s v%d sealed=%d %s", key, v, sealed, rec)
		}
		return out
	}
	// restored restores sp, checks the new space and its files, and returns its keys.
	day := time.Now().Format("02-01-2006")
	restored := func(sp int64, name string, vault bool) map[string]string {
		t.Helper()
		msg := waitRestore(t, srv, func(ctx context.Context) (string, error) { return srv.S3.RestoreFiles(ctx, cfg, snap, sp, "") })
		var id int64
		var isVault bool
		want := name + " (restored " + day + ")"
		if err := srv.Store.DB.QueryRow(`SELECT id, vault FROM spaces WHERE name=? AND kind='shared'`, want).Scan(&id, &isVault); err != nil || isVault != vault {
			t.Fatalf("no space %q (vault %v): %v; restore says %s", want, vault, err, msg)
		}
		if !strings.Contains(msg, "Restored 2 files") {
			t.Errorf("restore says: %s", msg)
		}
		bob.space = id
		for p, b := range plain {
			if got := bob.download(p); !bytes.Equal(got, b) {
				t.Errorf("%s/%s restored as %.20q", want, p, got)
			}
		}
		keys := keysOf(id)
		srv.Store.DB.Exec(`DELETE FROM spaces WHERE id=?`, id) // for the next round
		return keys
	}

	// While they exist: the keys as they are now.
	keys := keysOf(vault)
	if got := restored(vault, "Secret", true); fmt.Sprint(got) != fmt.Sprint(keys) || !strings.Contains(got["bob"], "Secret-key-2 v1 sealed=1 Secret-recovery") || got["dave"] != "" {
		t.Errorf("the restored vault's keys: %v, want %v", got, keys)
	}
	// A shared folder that exists gets its files in a folder.
	msg := waitRestore(t, srv, func(ctx context.Context) (string, error) { return srv.S3.RestoreFiles(ctx, cfg, snap, team, "") })
	bob.space = team
	if got := bob.download(backup.RestoreFolder(time.Now()) + "/x/y"); !strings.Contains(msg, "Restored 2 files") || !bytes.Equal(got, plain["x/y"]) {
		t.Errorf("restore of the shared folder: %s", msg)
	}

	// Deleted: the keys as they were in the snapshot, for members who are still users.
	srv.Store.DB.Exec(`DELETE FROM spaces WHERE id IN (?,?)`, vault, team)
	srv.Store.DB.Exec(`DELETE FROM users WHERE username='dave'`)
	got := restored(vault, "Secret", true)
	if len(got) != 2 || !strings.Contains(got["bob"], "Secret-key-1 v1 sealed=1 Secret-recovery") || got["carol"] == "" {
		t.Errorf("the deleted vault's keys: %v", got)
	}
	if got := restored(team, "Team", false); len(got) != 2 || !strings.Contains(got["bob"], "Team-key-1") {
		t.Errorf("the deleted shared folder's keys: %v", got)
	}
}

// TestBackupsPage covers the settings form and the scheduler.
func TestBackupsPage(t *testing.T) {
	srv, hs := newTestServer(t)
	s3 := s3test.New(t)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	c := login(t, srv, hs, "bob")
	c.key = gcrypto.NewKey()
	c.upload("a.txt", 0, []byte("first"), 200)

	hc := adminClient(t, hs)
	if b := getBody(t, hc, hs.URL+"/admin/"); !strings.Contains(b, `<div class="v">Not set up</div>`) {
		t.Errorf("the dashboard does not say backups are not set up")
	}
	page := getBody(t, hc, hs.URL+"/admin/backups")
	if !strings.Contains(page, `value="b2" selected`) || !strings.Contains(page, `name="limit_gb" type="number" min="0" step="any" required value="10"`) {
		t.Error("Backblaze with a 10 GB limit is not the default")
	}
	csrf := regexp.MustCompile(`name="csrf" value="([^"]+)"`).FindStringSubmatch(page)[1]
	form := url.Values{"csrf": {csrf}, "provider": {"other"}, "endpoint": {s3.URL}, "bucket": {"bkt"}, "folder": {"srv1"},
		"access_key": {"goodkey"}, "secret_key": {"top-secret"}, "keep": {"3"}, "limit_gb": {"10"}, "schedule": {"daily"}, "daily_at": {"03:15"}}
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
		{"HH:MM", "daily_at", "25:00"},
		{"not a backup key", "backup_key", "1234"},
		{"choose when", "schedule", "hourly"},
	} {
		body := post("/admin/backups/s3", bad[1:]...)
		if !strings.Contains(body, "Not saved: ") || !strings.Contains(body, bad[0]) {
			t.Errorf("%v was not refused as expected", bad)
		}
	}
	if got, _ := srv.Store.GetS3Backup(ctx); got != nil {
		t.Fatalf("refused settings were saved: %+v", got)
	}
	// Saving makes a backup key and shows it once.
	body := post("/admin/backups/s3")
	got, _ := srv.Store.GetS3Backup(ctx)
	if got == nil || got.BackupKey == "" || !strings.Contains(body, "Your new backup key") || !strings.Contains(body, got.BackupKey) {
		t.Fatalf("no new backup key shown: %+v", got)
	}
	if got.DailyAt != 3*60+15 || got.Schedule != "daily" || !got.Enabled {
		t.Errorf("schedule not saved: %+v", got)
	}
	if page = getBody(t, hc, hs.URL+"/admin/backups"); strings.Contains(page, got.BackupKey) {
		t.Error("the backup key is shown without asking")
	}
	if body = post("/admin/backups/s3/key"); !strings.Contains(body, got.BackupKey) {
		t.Error("Show backup key does not show it")
	}
	if ks := s3.Keys(""); len(ks) != 0 {
		t.Errorf("the connection test left %v", ks)
	}

	go srv.S3.Run(ctx)
	post("/admin/backups/s3/run")
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		if st := srv.S3.Status(); st.Job == "" {
			if st.Err != "" {
				t.Fatal(st.Err)
			}
			break
		}
		if time.Now().After(end) {
			t.Fatal("the backup did not finish")
		}
	}
	if page = getBody(t, hc, hs.URL+"/admin/backups"); !strings.Contains(page, "up to date") || !strings.Contains(page, "daily at 03:15") {
		t.Errorf("the page does not show the backup: %s", page)
	}
	if b := getBody(t, hc, hs.URL+"/admin/"); !strings.Contains(b, `<div class="v">1 snapshot</div>`) ||
		!strings.Contains(b, `<span class="badge good">successful</span>`) || !strings.Contains(b, "last backup just now") {
		t.Errorf("the dashboard does not show the backup")
	}
	if page = getBody(t, hc, hs.URL+"/admin/backups/restore"); !strings.Contains(page, "Restore files</button>") || strings.Contains(page, "Restore the whole server</button>") {
		t.Errorf("the restore page: %s", page)
	}

	// While a backup runs, the page shows its progress and not how the last
	// one ended; a page that followed it says how it ended.
	waitBackup := func() string {
		t.Helper()
		for end := time.Now().Add(20 * time.Second); srv.S3.Status().Job != ""; time.Sleep(100 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("the backup did not finish")
			}
		}
		return srv.S3.Status().Err
	}
	time.Sleep(1100 * time.Millisecond)
	s3.Fail = func(k string) bool { return strings.HasSuffix(k, "/database.enc") }
	post("/admin/backups/s3/run")
	if waitBackup() == "" || !strings.Contains(getBody(t, hc, hs.URL+"/admin/backups"), "failed:") {
		t.Fatal("the failed backup is not shown")
	}
	time.Sleep(1100 * time.Millisecond)
	gate := make(chan struct{})
	s3.Fail = func(string) bool { <-gate; return false }
	post("/admin/backups/s3/run")
	page = getBody(t, hc, hs.URL+"/admin/backups")
	if !strings.Contains(page, `data-running="backup"`) || !strings.Contains(page, `class="bar progress`) || strings.Contains(page, "failed:") {
		t.Errorf("while backing up after a failed backup: %s", page)
	}
	close(gate)
	if err := waitBackup(); err != "" {
		t.Fatal(err)
	}
	if page = getBody(t, hc, hs.URL+"/admin/backups?followed=backup"); !strings.Contains(page, "The backup finished at") || strings.Contains(page, "failed:") {
		t.Errorf("after following the backup: %s", page)
	}
	if page = getBody(t, hc, hs.URL+"/admin/backups"); strings.Contains(page, "The backup finished at") {
		t.Error("the page says a backup finished without having followed it")
	}

	// Keeping the secrets, changing a setting: the last backup still counts.
	// Another folder or key starts over.
	post("/admin/backups/s3", "secret_key", "", "keep", "5", "schedule", "continuous")
	now, _ := srv.Store.GetS3Backup(ctx)
	if now.SecretKey != "top-secret" || now.BackupKey != got.BackupKey || now.Keep != 5 || now.Schedule != "continuous" || !now.LastOK.Valid {
		t.Errorf("after changing a setting: %+v", now)
	}
	if body = post("/admin/backups/s3", "backup_key", gcrypto.NewBackupKey()); !strings.Contains(body, "different backup key") {
		t.Error("another key was accepted for the same folder")
	}
	post("/admin/backups/s3", "folder", "srv2")
	if now, _ = srv.Store.GetS3Backup(ctx); now.Folder != "srv2" || now.LastOK.Valid || now.State != "" {
		t.Errorf("after changing the folder: %+v", now)
	}
	// Turning it off works even if the storage is unreachable.
	s3.Close()
	if body := post("/admin/backups/s3", "folder", "srv2", "schedule", "off"); !strings.Contains(body, "turned off") {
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
		v = []string{s3test.New(t).URL, "bkt", "goodkey", "secret"}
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
	cfg := &db.S3Backup{Enabled: true, Schedule: "daily", Endpoint: v[0], Region: region, Bucket: v[1], Folder: "gocd-test",
		AccessKey: v[2], SecretKey: v[3], BackupKey: gcrypto.NewBackupKey(), Keep: 1}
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
	o, err := mc.GetObject(ctx, v[1], blobKeyOf(t, srv, "big.bin", "gocd-test"), minio.GetObjectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	r, err := gcrypto.NewDecryptReader(o, gcrypto.BackupCipherKey(cfg.BackupKey))
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.New()
	if _, err := io.Copy(h, r); err != nil {
		t.Fatal(err)
	}
	if hex.EncodeToString(h.Sum(nil)) != e.CipherSHA256 {
		t.Error("the large file differs in the bucket")
	}

	// It restores.
	snaps, err := srv.S3.Snapshots(ctx, cfg)
	if err != nil || len(snaps) != 1 {
		t.Fatalf("snapshots: %v %v", snaps, err)
	}
	waitRestore(t, srv, func(ctx context.Context) (string, error) {
		return srv.S3.RestoreFiles(ctx, cfg, snaps[0].Name, c.space, "")
	})
	if got := c.download(backup.RestoreFolder(time.Now()) + "/big.bin"); !bytes.Equal(got, big) {
		t.Error("the large file differs after the restore")
	}

	// With the files deleted for good, their 80 MB must really be gone.
	decode[any](t, c.do("DELETE", fmt.Sprintf("/spaces/%d/files?path=big.bin", c.space), nil, nil), 200)
	decode[any](t, c.do("DELETE", fmt.Sprintf("/spaces/%d/files?path=%s", c.space, url.QueryEscape(backup.RestoreFolder(time.Now()))), nil, nil), 200)
	if _, err := srv.Store.PurgeVersions(ctx, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	st := s3Backup(t, srv, cfg)
	if n, size := stored(); n != 4 || size > 1<<20 || st.Stored != size {
		t.Errorf("stored after deleting: %d versions, %d bytes, state %+v", n, size, st)
	}
}

func blobKeyOf(t *testing.T, srv *server.Server, path, folder string) string {
	t.Helper()
	var id, vol string
	if err := srv.Store.DB.QueryRow(`SELECT b.id, b.volume_id FROM files f JOIN blobs b ON b.id=f.blob_id WHERE f.path=? AND f.deleted=0`, path).Scan(&id, &vol); err != nil {
		t.Fatal(err)
	}
	return folder + "/files/" + vol + "/" + id[:2] + "/" + id[2:4] + "/" + id
}
