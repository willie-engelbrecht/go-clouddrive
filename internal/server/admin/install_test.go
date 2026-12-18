package admin

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInstallEndpoints(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "gocd.exe"), []byte("fake exe"), 0o644)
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
		!strings.Contains(b, "curl -fsSL "+pin+` -o "$tmp/go-clouddrive.x86_64.rpm" "$BASE/downloads/go-clouddrive.x86_64.rpm"`) {
		t.Errorf("install.sh: %d\n%s", code, b)
	}
	if code, b := get("/install.ps1"); code != 200 || !strings.Contains(b, "$base = '"+hs.URL+"'") ||
		!strings.Contains(b, "curl.exe -fsSL "+pin+` -o "$exe.new" "$base/downloads/gocd.exe"`) {
		t.Errorf("install.ps1: %d\n%s", code, b)
	}
	if code, b := get("/downloads/gocd.exe"); code != 200 || b != "fake exe" {
		t.Errorf("download: %d %q", code, b)
	}
	// Missing installer, files that are not installers, path tricks: 404.
	for _, p := range []string{"/downloads/go-clouddrive.x86_64.rpm", "/downloads/secret.txt", "/downloads/..%2fsecret.txt"} {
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
