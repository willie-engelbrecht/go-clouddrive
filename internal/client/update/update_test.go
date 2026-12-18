package update

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"go-clouddrive/internal/client/apiclient"
	"go-clouddrive/internal/shared/proto"
	"go-clouddrive/internal/shared/version"
)

func TestCheckAndDownload(t *testing.T) {
	payload := []byte("new client")
	sum := sha256.Sum256(payload)
	offer := proto.ClientUpdate{Version: "19-12-26.01", File: "go-clouddrive-19-12-26.01.exe", SHA256: hex.EncodeToString(sum[:]), Size: int64(len(payload))}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/client-update", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("os") != runtime.GOOS {
			t.Errorf("os=%q", r.URL.Query().Get("os"))
		}
		json.NewEncoder(w).Encode(offer)
	})
	mux.HandleFunc("GET /downloads/{name}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("name") == "damaged.exe" {
			w.Write([]byte("new cliENT"))
			return
		}
		w.Write(payload)
	})
	hs := httptest.NewServer(mux)
	defer hs.Close()
	api, err := apiclient.New(hs.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	defer func(v string) { version.Version = v }(version.Version)
	for _, c := range []struct {
		running, skip string
		want          bool
	}{
		{"dev", "", false},                    // development builds never update
		{"19-12-26.01", "", false},            // already current
		{"18-12-26.03", "19-12-26.01", false}, // that version failed to start before
		{"18-12-26.03", "", true},
		{"20-12-26.01", "", true}, // differs: the server may roll back
	} {
		version.Version = c.running
		u, err := Check(ctx, api, c.skip)
		if err != nil || (u != nil) != c.want {
			t.Errorf("running %s, skip %q: update %+v, err %v; want update %v", c.running, c.skip, u, err, c.want)
		}
	}

	dst := filepath.Join(t.TempDir(), "gocd.exe.new")
	if err := Download(ctx, api, &offer, dst); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(dst); string(b) != string(payload) {
		t.Errorf("downloaded %q", b)
	}
	bad := offer
	bad.File = "damaged.exe"
	dst2 := filepath.Join(t.TempDir(), "gocd.exe.new")
	if err := Download(ctx, api, &bad, dst2); err == nil || !strings.Contains(err.Error(), "damaged") {
		t.Errorf("damaged download: %v", err)
	}
	if _, err := os.Stat(dst2); err == nil {
		t.Error("damaged download was kept")
	}
}

// helperSrc is a stand-in client: it writes "<name>" to the marker file
// given as its argument, unless it is built to crash at start.
const helperSrc = `package main

import "os"

var name, crash string

func main() {
	if crash == "yes" {
		os.Exit(3)
	}
	os.WriteFile(os.Args[1], []byte(name), 0o600)
}
`

func buildHelper(t *testing.T, dir, name string, crash bool) string {
	t.Helper()
	src := filepath.Join(dir, "helper.go")
	os.WriteFile(src, []byte(helperSrc), 0o644)
	out := filepath.Join(dir, name+".bin")
	c := "no"
	if crash {
		c = "yes"
	}
	cmd := exec.Command("go", "build", "-o", out, "-ldflags", "-X main.name="+name+" -X main.crash="+c, src)
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build helper: %v\n%s", err, b)
	}
	return out
}

func TestReplace(t *testing.T) {
	src := t.TempDir()
	oldBin := buildHelper(t, src, "old", false)
	newBin := buildHelper(t, src, "new", false)
	crashBin := buildHelper(t, src, "crash", true)
	copyFile := func(from, to string) {
		b, err := os.ReadFile(from)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(to, b, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	waitMarker := func(marker, want string) {
		t.Helper()
		for range 100 {
			if b, _ := os.ReadFile(marker); string(b) == want {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		b, _ := os.ReadFile(marker)
		t.Fatalf("marker %q, want %q", b, want)
	}

	t.Run("new version starts", func(t *testing.T) {
		dir := t.TempDir()
		exe, marker := filepath.Join(dir, "gocd.exe"), filepath.Join(dir, Marker)
		copyFile(oldBin, exe)
		copyFile(newBin, exe+".new")
		if err := Replace(exe, exe+".new", []string{marker}, marker, 20*time.Second); err != nil {
			t.Fatal(err)
		}
		waitMarker(marker, "new")
		if b, _ := os.ReadFile(exe); len(b) == 0 {
			t.Fatal("no exe after update")
		}
		Cleanup(exe)
		if _, err := os.Stat(exe + ".old"); !os.IsNotExist(err) {
			t.Errorf("old version left behind: %v", err)
		}
	})

	t.Run("broken version is rolled back", func(t *testing.T) {
		dir := t.TempDir()
		exe, marker := filepath.Join(dir, "gocd.exe"), filepath.Join(dir, Marker)
		copyFile(oldBin, exe)
		copyFile(crashBin, exe+".new")
		err := Replace(exe, exe+".new", []string{marker}, marker, 20*time.Second)
		if err == nil || !strings.Contains(err.Error(), "stopped right after starting") {
			t.Fatalf("err %v", err)
		}
		waitMarker(marker, "old") // the old version was put back and started again
		if _, err := os.Stat(exe + ".old"); !os.IsNotExist(err) {
			t.Errorf("gocd.exe.old still there: %v", err)
		}
	})
}
