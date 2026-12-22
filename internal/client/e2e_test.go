package client_test

// End-to-end test: a real server (against the MySQL test database) and two
// sync clients in temporary folders. Skipped when no database is configured
// (set GOCD_TEST_ENV to an env file, see .env.example).

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go-clouddrive/internal/client/core"
	"go-clouddrive/internal/server"
	"go-clouddrive/internal/server/config"
)

type autoPrompt struct{ pass string }

func (p autoPrompt) TrustCertificate(string, bool) bool    { return true }
func (p autoPrompt) NewPassphrase() (string, error)        { return p.pass, nil }
func (p autoPrompt) Passphrase(retry bool) (string, error) { return p.pass, nil }
func (p autoPrompt) ShowRecoveryKey(key string)            { lastRecoveryKey = key }

// lastRecoveryKey is the recovery key last shown to a test client.
var lastRecoveryKey string

func startServer(t *testing.T) (*server.Server, string) {
	envFile := os.Getenv("GOCD_TEST_ENV")
	if envFile == "" {
		envFile = "../../.env"
	}
	cfg, err := config.Load(envFile)
	if err != nil {
		t.Skipf("no database configured: %v", err)
	}
	testDB := os.Getenv("DB_TEST_NAME")
	if testDB == "" || testDB == cfg.DBName {
		t.Skip("DB_TEST_NAME must be set and differ from DB_NAME")
	}
	testDB += "_e2e" // each test package gets its own database (they run in parallel)
	root, _ := sql.Open("mysql", cfg.DSN(""))
	defer root.Close()
	if _, err := root.Exec("DROP DATABASE IF EXISTS `" + testDB + "`"); err != nil {
		t.Skipf("cannot reach test database: %v", err)
	}
	root.Exec("CREATE DATABASE `" + testDB + "` CHARACTER SET utf8mb4 COLLATE utf8mb4_bin")
	cfg.AdminPassword = "adminpass123"
	cfg.DefaultVolumePath = t.TempDir()
	srv, err := server.New(context.Background(), cfg, testDB)
	if err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewServer(srv.Handler)
	t.Cleanup(func() { hs.Close(); srv.Store.Close() })
	return srv, hs.URL
}

func newClient(t *testing.T, srv *server.Server, url, name string) (*core.Client, string) {
	c, dir, err := signIn(t, srv, url, "e2e", name, autoPrompt{"e2e passphrase"})
	if err != nil {
		t.Fatal(err)
	}
	return c, dir
}

// signIn starts a client for user signed in with prompt's answers.
func signIn(t *testing.T, srv *server.Server, url, user, name string, prompt core.Prompter) (*core.Client, string, error) {
	t.Setenv("GOCD_NO_KEYRING", "1")
	dir := t.TempDir()
	syncDir := filepath.Join(dir, "sync")
	logf, _ := os.Create(filepath.Join(dir, "log.txt"))
	t.Cleanup(func() {
		logf.Close()
		if d := os.Getenv("GOCD_E2E_LOGDIR"); d != "" {
			b, _ := os.ReadFile(filepath.Join(dir, "log.txt"))
			os.WriteFile(filepath.Join(d, name+".log"), b, 0o644)
		}
		if t.Failed() {
			b, _ := os.ReadFile(filepath.Join(dir, "log.txt"))
			t.Logf("--- %s log ---\n%s", name, b)
		}
	})
	c, err := core.Open(filepath.Join(dir, "cfg"), slog.New(slog.NewTextHandler(logf, nil)))
	if err != nil {
		t.Fatal(err)
	}
	c.Cfg.SyncDir = syncDir
	t.Cleanup(c.Close)
	u, err := srv.Store.GetUserByName(context.Background(), user)
	if err != nil {
		t.Fatal(err)
	}
	tok, _ := srv.Store.CreateToken(context.Background(), u.ID, name)
	if err := c.Login(context.Background(), url, user, tok, prompt); err != nil {
		return nil, "", err
	}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	return c, syncDir, nil
}

func snapshot(root string) map[string]string {
	m := map[string]string{}
	filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		r, _ := filepath.Rel(root, p)
		r = filepath.ToSlash(r)
		if strings.HasPrefix(r, ".gocd-tmp") || r == "." {
			if d.IsDir() && r != "." {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			m[r+"/"] = "dir"
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			m[r] = "unreadable"
			return nil
		}
		s := sha256.Sum256(b)
		m[r] = hex.EncodeToString(s[:])
		return nil
	})
	return m
}

func waitSame(t *testing.T, a, b string, timeout time.Duration) map[string]string {
	t.Helper()
	start := time.Now()
	deadline := start.Add(timeout)
	for {
		sa, sb := snapshot(a), snapshot(b)
		if fmt.Sprint(sa) == fmt.Sprint(sb) {
			t.Logf("in sync after %s (%d entries)", time.Since(start).Round(100*time.Millisecond), len(sa))
			return sa
		}
		if time.Now().After(deadline) {
			for k, v := range sa {
				if sb[k] != v {
					t.Errorf("differs: %s", k)
				}
			}
			for k := range sb {
				if _, ok := sa[k]; !ok {
					t.Errorf("only in B: %s", k)
				}
			}
			t.Fatalf("folders did not converge within %s", timeout)
		}
		time.Sleep(300 * time.Millisecond)
	}
}

func write(t *testing.T, path string, data []byte) {
	t.Helper()
	os.MkdirAll(filepath.Dir(path), 0o755)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func random(n int) []byte { b := make([]byte, n); rand.Read(b); return b }

func TestTwoClientsSync(t *testing.T) {
	srv, url := startServer(t)
	if _, err := srv.Store.CreateUser(context.Background(), "e2e", "user", 0); err != nil {
		t.Fatal(err)
	}
	ca, a := newClient(t, srv, url, "A")
	_, b := newClient(t, srv, url, "B")

	// Bulk: many small files in folders plus large multi-chunk files.
	for i := range 120 {
		write(t, filepath.Join(a, fmt.Sprintf("dir%d", i%4), "sub", fmt.Sprintf("f%03d.txt", i)), random(i*97))
	}
	write(t, filepath.Join(a, "big", "one.bin"), random(5<<20+123))
	write(t, filepath.Join(a, "big", "two.bin"), random(3<<20))
	write(t, filepath.Join(a, "ünïcödé name.txt"), []byte("hello"))
	snap := waitSame(t, a, b, 90*time.Second)
	if len(snap) < 120 {
		t.Fatalf("only %d entries synced", len(snap))
	}

	t.Run("edit both directions", func(t *testing.T) {
		write(t, filepath.Join(a, "dir0", "sub", "f000.txt"), []byte("edited on A"))
		waitSame(t, a, b, 30*time.Second)
		write(t, filepath.Join(b, "dir1", "sub", "f001.txt"), []byte("edited on B"))
		waitSame(t, a, b, 30*time.Second)
	})

	t.Run("rename file and folder", func(t *testing.T) {
		before := ca.Stats.FilesUp.Load()
		if err := os.Rename(filepath.Join(a, "big", "one.bin"), filepath.Join(a, "big", "renamed.bin")); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(filepath.Join(a, "dir2"), filepath.Join(a, "dir2-renamed")); err != nil {
			t.Fatal(err)
		}
		waitSame(t, a, b, 30*time.Second)
		if n := ca.Stats.FilesUp.Load() - before; n != 0 {
			t.Errorf("renames re-uploaded %d files, want server-side moves", n)
		}
	})

	t.Run("delete folder", func(t *testing.T) {
		os.RemoveAll(filepath.Join(b, "dir3"))
		waitSame(t, a, b, 30*time.Second)
		if _, err := os.Stat(filepath.Join(a, "dir3")); err == nil {
			t.Fatal("dir3 still exists on A")
		}
	})

	t.Run("empty folder", func(t *testing.T) {
		os.MkdirAll(filepath.Join(a, "empty", "nested"), 0o755)
		waitSame(t, a, b, 30*time.Second)
	})

	t.Run("conflict keeps both versions", func(t *testing.T) {
		// Pause A so both edits happen against the same base version.
		ca.SetPaused(true)
		write(t, filepath.Join(a, "dir0", "sub", "f004.txt"), []byte("A's version"))
		write(t, filepath.Join(b, "dir0", "sub", "f004.txt"), []byte("B's version"))
		time.Sleep(5 * time.Second) // B uploads first
		ca.SetPaused(false)
		snap := waitSame(t, a, b, 30*time.Second)
		var contents []string
		for p := range snap {
			if strings.HasPrefix(p, "dir0/sub/f004") {
				data, _ := os.ReadFile(filepath.Join(a, filepath.FromSlash(p)))
				contents = append(contents, string(data))
			}
		}
		joined := strings.Join(contents, "|")
		if len(contents) != 2 || !strings.Contains(joined, "A's version") || !strings.Contains(joined, "B's version") {
			t.Fatalf("expected the file and a conflict copy with both versions, got %q", contents)
		}
	})

	// History and stats were recorded.
	if h := ca.State.History(10); len(h) == 0 {
		t.Error("no transfer history recorded")
	}
	if ca.Stats.TotalUp.Load() == 0 {
		t.Error("no upload bytes counted")
	}
}
