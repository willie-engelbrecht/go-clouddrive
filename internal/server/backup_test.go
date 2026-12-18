package server_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"io"
	"os"
	"testing"

	"go-clouddrive/internal/server/backup"
	"go-clouddrive/internal/server/config"
	"go-clouddrive/internal/shared/gcrypto"
)

// TestBackupRestore dumps a database with users, keys (binary), files and
// NULLs, restores the dump into a second database and compares every table.
func TestBackupRestore(t *testing.T) {
	srv, hs := newTestServer(t)
	ctx := context.Background()
	c := login(t, srv, hs, "bob")
	c.key = gcrypto.NewKey()
	c.upload("a/b.txt", 0, []byte("it's a \"quoted\"\x00 file"), 200)
	srv.Store.SetDeviceLatency(ctx, deviceOf(t, srv, c), 3.25)

	b := &backup.Backups{DB: srv.Store.DB, Dir: t.TempDir(), Keep: 2}
	for range 3 {
		if _, err := b.Now(ctx); err != nil {
			t.Fatal(err)
		}
	}
	list, err := b.List()
	if err != nil || len(list) == 0 || len(list) > 2 {
		t.Fatalf("backups kept: %v %v (want at most 2)", list, err)
	}

	// Restore into a second database.
	cfg, _ := config.Load(envFileForTest())
	var src string
	srv.Store.DB.QueryRow("SELECT DATABASE()").Scan(&src)
	dst := src + "_restore"
	root, err := sql.Open("mysql", cfg.DSN(""))
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	root.Exec("DROP DATABASE IF EXISTS `" + dst + "`")
	if _, err := root.Exec("CREATE DATABASE `" + dst + "` CHARACTER SET utf8mb4 COLLATE utf8mb4_bin"); err != nil {
		t.Fatal(err)
	}
	defer root.Exec("DROP DATABASE IF EXISTS `" + dst + "`")
	f, err := os.Open(b.Path(list[0].Name))
	if err != nil {
		t.Fatal(err)
	}
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	dump, _ := io.ReadAll(zr)
	f.Close()
	rdb, err := sql.Open("mysql", cfg.DSN(dst))
	if err != nil {
		t.Fatal(err)
	}
	defer rdb.Close()
	if _, err := rdb.Exec(string(dump)); err != nil {
		t.Fatalf("restore: %v", err)
	}

	rows, err := srv.Store.DB.Query(`SELECT table_name FROM information_schema.tables WHERE table_schema=DATABASE()`)
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var n string
		rows.Scan(&n)
		tables = append(tables, n)
	}
	rows.Close()
	if len(tables) < 10 {
		t.Fatalf("only %d tables", len(tables))
	}
	for _, tb := range tables {
		var n1, n2 string
		var s1, s2 sql.NullInt64
		srv.Store.DB.QueryRow("CHECKSUM TABLE `"+tb+"`").Scan(&n1, &s1)
		rdb.QueryRow("CHECKSUM TABLE `"+tb+"`").Scan(&n2, &s2)
		if s1 != s2 {
			t.Errorf("table %s differs after restore (%v vs %v)", tb, s1, s2)
		}
	}
	var key []byte
	rdb.QueryRow("SELECT token_hash FROM tokens LIMIT 1").Scan(&key)
	if len(key) != 32 || bytes.Equal(key, make([]byte, 32)) {
		t.Fatalf("binary column not restored: %x", key)
	}
}

func envFileForTest() string {
	if f := os.Getenv("GOCD_TEST_ENV"); f != "" {
		return f
	}
	return "../../.env"
}
