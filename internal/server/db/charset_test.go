package db

import (
	"context"
	"database/sql"
	"io/fs"
	"os"
	"sort"
	"testing"
	"time"

	"go-clouddrive/internal/server/config"
)

// TestLatin1Database upgrades a database made with a latin1 default (MariaDB
// before 11.6): names that latin1 cannot hold must then be stored, and what
// was there must read the same.
func TestLatin1Database(t *testing.T) {
	envFile := os.Getenv("GOCD_TEST_ENV")
	if envFile == "" {
		envFile = "../../../.env"
	}
	cfg, err := config.Load(envFile)
	if err != nil {
		t.Skipf("no database configured: %v", err)
	}
	testDB := os.Getenv("DB_TEST_NAME")
	if testDB == "" {
		testDB = "gocd_test"
	}
	testDB += "_charset"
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
	if _, err := root.Exec("CREATE DATABASE `" + testDB + "` CHARACTER SET latin1 COLLATE latin1_swedish_ci"); err != nil {
		t.Fatal(err)
	}
	defer root.Exec("DROP DATABASE `" + testDB + "`")

	// The database as servers before 0011 left it, with a user in it.
	ctx := context.Background()
	old, err := sql.Open("mysql", cfg.DSN(testDB))
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	if _, err := old.Exec(`CREATE TABLE schema_migrations (
		name VARCHAR(255) PRIMARY KEY, applied_at DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3))`); err != nil {
		t.Fatal(err)
	}
	names, _ := fs.Glob(migrations, "migrations/*.sql")
	sort.Strings(names)
	for _, name := range names {
		if name >= "migrations/0011" {
			break
		}
		body, _ := migrations.ReadFile(name)
		if _, err := old.Exec(string(body)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, err := old.Exec(`INSERT INTO schema_migrations(name) VALUES (?)`, name); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := old.Exec(`INSERT INTO users(username) VALUES ('jörg')`); err != nil {
		t.Fatal(err)
	}

	st, err := Open(ctx, cfg.DSN(testDB), 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var name string
	if err := st.DB.QueryRow(`SELECT username FROM users`).Scan(&name); err != nil || name != "jörg" {
		t.Fatalf("user after the upgrade: %q %v", name, err)
	}
	// Names from the server log, a Chinese one and an emoji.
	for i, p := range []string{"╡nhM.txt", "≤ç≤çé.doc", "∩ë¿.mp3", "文件.pdf", "party 🎉.jpg"} {
		if _, err := st.DB.Exec(`INSERT INTO spaces(kind, name, owner_user_id) SELECT 'personal', ?, id FROM users`, p); err != nil {
			t.Fatalf("space name %q: %v", p, err)
		}
		if _, err := st.DB.Exec(`INSERT INTO files(space_id, path, path_hash, seq) SELECT MAX(id), ?, UNHEX(SHA2(?, 256)), 1 FROM spaces`, p, p); err != nil {
			t.Fatalf("path %q: %v", p, err)
		}
		var got string
		if err := st.DB.QueryRow(`SELECT path FROM files ORDER BY id DESC LIMIT 1`).Scan(&got); err != nil || got != p {
			t.Fatalf("path %d: %q %v", i, got, err)
		}
	}
	// Case matters in names, as in the databases the tests make.
	if _, err := st.DB.Exec(`INSERT INTO users(username) VALUES ('JÖRG')`); err != nil {
		t.Fatalf("a name differing only in case: %v", err)
	}
	var n int
	if err := st.DB.QueryRow(`SELECT COUNT(*) FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = DATABASE()
		AND CHARACTER_SET_NAME IS NOT NULL AND COLLATION_NAME <> 'utf8mb4_bin'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d text columns not utf8mb4_bin (%v)", n, err)
	}
	var def string
	if err := st.DB.QueryRow(`SELECT @@collation_database`).Scan(&def); err != nil || def != "utf8mb4_bin" {
		t.Fatalf("database default %q %v", def, err)
	}
}
