package admin

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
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
	os.WriteFile(filepath.Join(dir, "go-clouddrive-18-12-26.01_amd64.deb"), []byte("fake deb"), 0o644)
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
		!strings.Contains(b, "PKG='go-clouddrive-18-12-26.01.x86_64.rpm'") || !strings.Contains(b, "PKG='go-clouddrive-18-12-26.01_amd64.deb'") ||
		!strings.Contains(b, "curl -fsSL "+pin+` -o "$tmp/$PKG" "$BASE/downloads/$PKG"`) {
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
	if code, b := get("/downloads/go-clouddrive-18-12-26.01_amd64.deb"); code != 200 || b != "fake deb" {
		t.Errorf("download deb: %d %q", code, b)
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

// install.sh installs the RPM with dnf or the .deb with apt. On an update,
// after that succeeds, it stops the running client (SIGTERM, then SIGKILL if
// it is still there) and only then starts the new one, which could not open
// its database otherwise.
func TestInstallShRestartsClient(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	var script strings.Builder
	if err := installSh.Execute(&script, map[string]string{"Base": "https://x", "Server": "https://x", "CurlTLS": "", "RPM": "c.rpm", "DEB": "c.deb"}); err != nil {
		t.Fatal(err)
	}
	// The script sees only the stubs and the few real tools it needs, so
	// which of dnf and apt-get it finds is up to the test.
	tools := map[string]string{}
	for _, name := range []string{"mktemp", "rm", "chmod", "sleep"} {
		p, err := exec.LookPath(name)
		if err != nil {
			t.Skip("no " + name)
		}
		tools[name] = filepath.ToSlash(p)
	}
	run := func(t *testing.T, pm string, running, dnfFails bool) string {
		dir := t.TempDir()
		bin := filepath.Join(dir, "bin")
		os.Mkdir(bin, 0o755)
		stub := func(name, body string) {
			os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755)
		}
		for name, p := range tools {
			stub(name, `exec "`+p+`" "$@"`)
		}
		stub("uname", "echo x86_64")
		stub("id", "echo 1000")
		stub("sudo", `"$@"`)
		stub("nohup", `"$@"`)
		stub("curl", "true")
		stub(pm, `echo "`+pm+` $*" >> "$LOG"; [ -z "$DNF_FAILS" ]`)
		stub("pgrep", `[ -f "$RUNNING" ]`)
		stub("pkill", `echo "pkill $1" >> "$LOG"; rm -f "$RUNNING"`)
		stub("gocd", `echo "gocd $*" >> "$LOG"`)
		log, flag := filepath.Join(dir, "log"), filepath.Join(dir, "running")
		if running {
			os.WriteFile(flag, nil, 0o644)
		}
		cmd := exec.Command(sh, "-c", script.String())
		cmd.Env = append(os.Environ(), "PATH="+bin,
			"LOG="+log, "RUNNING="+flag, "DISPLAY=:0")
		if dnfFails {
			cmd.Env = append(cmd.Env, "DNF_FAILS=1")
		}
		out, err := cmd.CombinedOutput()
		if (err != nil) != dnfFails {
			t.Fatalf("script: %v\n%s", err, out)
		}
		// gocd starts in the background.
		for i := 0; i < 50 && !dnfFails; i++ {
			if b, _ := os.ReadFile(log); strings.Contains(string(b), "gocd") {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		b, _ := os.ReadFile(log)
		return strings.ReplaceAll(string(b), "\r", "")
	}
	tmpPkg := func(log, pm, pkg string) string { // the package path is in the temp dir
		if i, j := strings.Index(log, pm+" install -y "), strings.Index(log, "/"+pkg+"\n"); i >= 0 && j > i {
			return log[:i] + pm + " install -y " + pkg + log[j+len(pkg)+1:]
		}
		return log
	}
	for _, c := range []struct{ pm, pkg string }{{"dnf", "c.rpm"}, {"apt-get", "c.deb"}} {
		inst := c.pm + " install -y " + c.pkg + "\n"
		if got, want := tmpPkg(run(t, c.pm, true, false), c.pm, c.pkg), inst+"pkill -TERM\npkill -KILL\ngocd --server https://x\n"; got != want {
			t.Errorf("%s: update with a running client:\n%s\nwant\n%s", c.pm, got, want)
		}
		if got, want := tmpPkg(run(t, c.pm, false, false), c.pm, c.pkg), inst+"gocd --server https://x\n"; got != want {
			t.Errorf("%s: first install:\n%s\nwant\n%s", c.pm, got, want)
		}
		if got, want := tmpPkg(run(t, c.pm, true, true), c.pm, c.pkg), inst; got != want {
			t.Errorf("%s fails: the running client must stay:\n%s\nwant\n%s", c.pm, got, want)
		}
	}
}
