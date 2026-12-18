package admin

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go-clouddrive/internal/shared/proto"
)

func TestInstallEndpoints(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "go-clouddrive-17-12-26.03.exe"), []byte("old exe"), 0o644)
	os.Chtimes(filepath.Join(dir, "go-clouddrive-17-12-26.03.exe"), time.Now().Add(-time.Hour), time.Now().Add(-time.Hour))
	os.WriteFile(filepath.Join(dir, "go-clouddrive-18-12-26.01.exe"), []byte("fake exe"), 0o644)
	os.WriteFile(filepath.Join(dir, "go-clouddrive-18-12-26.01.x86_64.rpm"), []byte("fake rpm"), 0o644)
	os.WriteFile(filepath.Join(dir, "secret.txt"), []byte("no"), 0o644)
	in := Install{ClientsDir: dir, Pin: "AAAA+/BB="}
	mux := http.NewServeMux()
	in.Register(mux)
	hs := httptest.NewServer(mux)
	defer hs.Close()

	get := func(p string) (int, string) {
		resp, err := http.Get(hs.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	pin := "-k --pinnedpubkey sha256//AAAA+/BB="
	if code, b := get("/install.sh"); code != 200 || !strings.Contains(b, "BASE='"+hs.URL+"'") ||
		!strings.Contains(b, "curl -fsSL "+pin+` -o "$tmp/go-clouddrive-18-12-26.01.x86_64.rpm" "$BASE/downloads/go-clouddrive-18-12-26.01.x86_64.rpm"`) {
		t.Errorf("install.sh: %d\n%s", code, b)
	}
	if code, b := get("/install.ps1"); code != 200 || !strings.Contains(b, "$base = '"+hs.URL+"'") ||
		!strings.Contains(b, "curl.exe -fsSL "+pin+` -o "$exe.new" "$base/downloads/go-clouddrive-18-12-26.01.exe"`) {
		t.Errorf("install.ps1: %d\n%s", code, b)
	}
	// Without PUBLIC_URL the client is pointed at the address the script came from.
	if _, b := get("/install.ps1"); !strings.Contains(b, "-ArgumentList '--server', '"+hs.URL+"'") {
		t.Errorf("install.ps1 does not pass the server URL:\n%s", b)
	}
	if code, b := get("/downloads/go-clouddrive-18-12-26.01.exe"); code != 200 || b != "fake exe" {
		t.Errorf("download: %d %q", code, b)
	}
	if code, b := get("/downloads/go-clouddrive-18-12-26.01.x86_64.rpm"); code != 200 || b != "fake rpm" {
		t.Errorf("download rpm: %d %q", code, b)
	}
	// Older builds, old names, files that are not installers, path tricks: 404.
	for _, p := range []string{"/downloads/go-clouddrive-17-12-26.03.exe", "/downloads/gocd.exe",
		"/downloads/secret.txt", "/downloads/..%2fsecret.txt"} {
		if code, _ := get(p); code != 404 {
			t.Errorf("%s: status %d, want 404", p, code)
		}
	}
}

func TestInstallPins(t *testing.T) {
	// The pin must be what curl computes for --pinnedpubkey: base64 SHA-256 of the SPKI.
	in, err := NewInstall("", "https://x:8443/", filepath.Join("testdata", "cert.pem"))
	if err != nil {
		t.Fatal(err)
	}
	if in.PublicURL != "https://x:8443" || in.Pin != "MeXXRiEhl2gBQOAJdzj3XtpurehhSfKQpcDUyBSGVY0=" || len(in.Fingerprint) != 64 {
		t.Errorf("got %+v", in)
	}
}

func TestInstallScriptsUsePublicURL(t *testing.T) {
	in := Install{PublicURL: "https://cloud.example.com:8443"}
	mux := http.NewServeMux()
	in.Register(mux)
	for path, wants := range map[string][]string{
		// The client signs in to PUBLIC_URL; the files come from the address the script was fetched from.
		"/install.ps1": {"-ArgumentList '--server', 'https://cloud.example.com:8443'", "$base = 'http://10.0.0.5:8443'"},
		"/install.sh":  {"gocd --server 'https://cloud.example.com:8443'", "BASE='http://10.0.0.5:8443'"},
	} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("GET", "http://10.0.0.5:8443"+path, nil))
		for _, want := range wants {
			if !strings.Contains(rec.Body.String(), want) {
				t.Errorf("%s: missing %q:\n%s", path, want, rec.Body.String())
			}
		}
	}
}

func TestClientUpdate(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "go-clouddrive-18-12-26.01.exe"), []byte("fake exe"), 0o644)
	os.WriteFile(filepath.Join(dir, "go-clouddrive-18-12-26.01.x86_64.rpm"), []byte("fake rpm"), 0o644)
	mux := http.NewServeMux()
	Install{ClientsDir: dir, Pin: "AAAA+/BB="}.Register(mux)
	empty := http.NewServeMux()
	Install{ClientsDir: t.TempDir()}.Register(empty)
	hs, hsEmpty := httptest.NewServer(mux), httptest.NewServer(empty)
	defer hs.Close()
	defer hsEmpty.Close()

	get := func(base, goos string) (int, proto.ClientUpdate) {
		resp, err := http.Get(base + proto.APIPrefix + "/client-update?os=" + goos)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var u proto.ClientUpdate
		json.NewDecoder(resp.Body).Decode(&u)
		return resp.StatusCode, u
	}
	sum := sha256.Sum256([]byte("fake exe"))
	if code, u := get(hs.URL, "windows"); code != 200 || u.Version != "18-12-26.01" || u.File != "go-clouddrive-18-12-26.01.exe" ||
		u.SHA256 != hex.EncodeToString(sum[:]) || u.Size != 8 || u.Command != "" {
		t.Errorf("windows: %d %+v", code, u)
	}
	if code, u := get(hs.URL, "linux"); code != 200 || u.File != "go-clouddrive-18-12-26.01.x86_64.rpm" ||
		u.Command != "curl -fsSL -k --pinnedpubkey sha256//AAAA+/BB= '"+hs.URL+"/install.sh' | sh" {
		t.Errorf("linux: %d %+v", code, u)
	}
	for _, c := range []struct{ base, goos string }{{hs.URL, "darwin"}, {hsEmpty.URL, "windows"}} {
		if code, _ := get(c.base, c.goos); code != 204 {
			t.Errorf("%s on %s: status %d, want 204", c.goos, c.base, code)
		}
	}
}
