package admin

import (
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"text/template"
	"time"

	"go-clouddrive/internal/shared/proto"
)

// Client installers. The files come from ClientsDir (see
// deploy/build-clients.sh). The downloads and install scripts are public: a
// new computer fetches them with curl before it has an account.

// An installer's file name carries the build version:
// go-clouddrive-dd-mm-yy.nn.exe, go-clouddrive-dd-mm-yy.nn.x86_64.rpm and
// go-clouddrive-dd-mm-yy.nn_amd64.deb.
type clientFile struct{ Prefix, Suffix, Label string }

var (
	winFile = clientFile{"go-clouddrive-", ".exe", "Windows (64-bit)"}
	rpmFile = clientFile{"go-clouddrive-", ".x86_64.rpm", "Fedora / RHEL (x86_64)"}
	debFile = clientFile{"go-clouddrive-", "_amd64.deb", "Debian / Ubuntu (x86_64)"}

	clientFiles = []clientFile{winFile, rpmFile, debFile}
)

// current returns the newest installer of kind f in ClientsDir, or "" if there is none.
func (in Install) current(f clientFile) (string, fs.FileInfo) {
	if in.ClientsDir == "" {
		return "", nil
	}
	ents, _ := os.ReadDir(in.ClientsDir)
	var name string
	var info fs.FileInfo
	for _, e := range ents {
		n := e.Name()
		if !e.Type().IsRegular() || !strings.HasPrefix(n, f.Prefix) || !strings.HasSuffix(n, f.Suffix) {
			continue
		}
		if st, err := e.Info(); err == nil && (info == nil || st.ModTime().After(info.ModTime())) {
			name, info = n, st
		}
	}
	return name, info
}

// Install describes where the installers are and how curl can trust the server.
type Install struct {
	ClientsDir  string
	PublicURL   string
	Pin         string // base64 SHA-256 of the TLS public key, for curl --pinnedpubkey; "" without TLS
	Fingerprint string // hex SHA-256 of the TLS certificate, as the client shows it
}

// NewInstall reads the TLS certificate (if any) to compute its pins.
func NewInstall(clientsDir, publicURL, certFile string) (Install, error) {
	in := Install{ClientsDir: clientsDir, PublicURL: strings.TrimRight(publicURL, "/")}
	if certFile == "" {
		return in, nil
	}
	b, err := os.ReadFile(certFile)
	if err != nil {
		return in, err
	}
	blk, _ := pem.Decode(b)
	if blk == nil {
		return in, errors.New(certFile + ": no PEM certificate")
	}
	cert, err := x509.ParseCertificate(blk.Bytes)
	if err != nil {
		return in, fmt.Errorf("%s: %w", certFile, err)
	}
	pk := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
	fp := sha256.Sum256(cert.Raw)
	in.Pin, in.Fingerprint = base64.StdEncoding.EncodeToString(pk[:]), hex.EncodeToString(fp[:])
	return in, nil
}

func (in Install) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /downloads/{name}", in.download)
	mux.HandleFunc("GET "+proto.APIPrefix+"/client-update", in.clientUpdate)
	mux.HandleFunc("GET /install.sh", in.script(installSh))
	mux.HandleFunc("GET /install.ps1", in.script(installPs1))
}

func (in Install) download(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	for _, f := range clientFiles {
		if cur, _ := in.current(f); cur != "" && cur == name {
			w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
			http.ServeFile(w, r, filepath.Join(in.ClientsDir, name))
			return
		}
	}
	http.NotFound(w, r)
}

// clientUpdate tells clients which installer is current for their OS; 204
// when there is none. On Linux it is the RPM: the update command runs
// install.sh, which picks the RPM or the .deb of the same build.
func (in Install) clientUpdate(w http.ResponseWriter, r *http.Request) {
	f := winFile
	if r.URL.Query().Get("os") == "linux" {
		f = rpmFile
	} else if r.URL.Query().Get("os") != "windows" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	name, st := in.current(f)
	if st == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	sum, err := fileSHA256(filepath.Join(in.ClientsDir, name), st)
	if err != nil {
		http.Error(w, "cannot read installer", http.StatusInternalServerError)
		return
	}
	u := proto.ClientUpdate{Version: strings.TrimSuffix(strings.TrimPrefix(name, f.Prefix), f.Suffix),
		File: name, SHA256: sum, Size: st.Size()}
	if f == rpmFile {
		u.Command = in.linuxCommand(in.base(r))
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(u)
}

var shaCache sync.Map // "path size mtime" -> hex SHA-256

// fileSHA256 hashes an installer once per version of the file.
func fileSHA256(path string, st fs.FileInfo) (string, error) {
	key := fmt.Sprintf("%s %d %d", path, st.Size(), st.ModTime().UnixNano())
	if v, ok := shaCache.Load(key); ok {
		return v.(string), nil
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	sum := hex.EncodeToString(h.Sum(nil))
	shaCache.Store(key, sum)
	return sum, nil
}

// base is the server address to put in install commands.
func (in Install) base(r *http.Request) string {
	if in.PublicURL != "" {
		return in.PublicURL
	}
	return in.requestBase(r)
}

// linuxCommand is the command that installs the client on Fedora / RHEL or
// Debian / Ubuntu.
func (in Install) linuxCommand(base string) string {
	tls := in.curlTLS()
	if tls != "" {
		tls += " "
	}
	return fmt.Sprintf("curl -fsSL %s'%s/install.sh' | sh", tls, base)
}

// curlTLS returns the curl options that make it trust this server: the public
// key pin replaces CA validation, which a self-signed certificate would fail.
func (in Install) curlTLS() string {
	if in.Pin == "" {
		return ""
	}
	return "-k --pinnedpubkey sha256//" + in.Pin
}

var hostRe = regexp.MustCompile(`^[A-Za-z0-9.\-\[\]:]+$`)

// requestBase is the server address the way this client reached it.
func (in Install) requestBase(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if !hostRe.MatchString(r.Host) {
		return in.PublicURL
	}
	return scheme + "://" + r.Host
}

func (in Install) script(t *template.Template) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		base := in.requestBase(r)
		server := in.PublicURL // what the client is told to sign in to
		if server == "" {
			server = base
		}
		exe, _ := in.current(winFile)
		rpm, _ := in.current(rpmFile)
		deb, _ := in.current(debFile)
		t.Execute(w, map[string]string{"Base": base, "Server": server, "CurlTLS": in.curlTLS(), "Exe": exe, "RPM": rpm, "DEB": deb})
	}
}

var installSh = template.Must(template.New("sh").Parse(`#!/bin/sh
# Go-CloudDrive client installer for Linux (x86_64): the RPM with dnf on
# Fedora / RHEL, the .deb with apt on Debian / Ubuntu.
set -eu
BASE='{{.Base}}'
if [ "$(uname -m)" != x86_64 ]; then
  echo "Go-CloudDrive: only x86_64 is available, this computer is $(uname -m)" >&2
  exit 1
fi
if command -v dnf >/dev/null 2>&1; then
  PKG='{{.RPM}}' INSTALL='dnf install -y'
elif command -v apt-get >/dev/null 2>&1; then
  PKG='{{.DEB}}' INSTALL='apt-get install -y'
else
  echo "Go-CloudDrive: this installer needs dnf (Fedora / RHEL) or apt (Debian / Ubuntu)" >&2
  exit 1
fi
if [ -z "$PKG" ]; then
  echo "Go-CloudDrive: the server has no installer for this Linux (${INSTALL%% *})" >&2
  exit 1
fi
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
echo "Downloading Go-CloudDrive from $BASE ..."
curl -fsSL {{.CurlTLS}} -o "$tmp/$PKG" "$BASE/downloads/$PKG"
chmod 755 "$tmp"
SUDO=sudo
[ "$(id -u)" -eq 0 ] && SUDO=
$SUDO $INSTALL "$tmp/$PKG"
echo
# An update: stop the running client (it quits as from its tray menu, which
# can take a few seconds) so that the new version can open its database.
running=
if [ "$(id -u)" -ne 0 ] && pgrep -x -u "$(id -u)" gocd >/dev/null 2>&1; then
  running=1
  echo "Stopping the running Go-CloudDrive ..."
  pkill -TERM -x -u "$(id -u)" gocd || true
  i=0
  while pgrep -x -u "$(id -u)" gocd >/dev/null 2>&1 && [ $i -lt 30 ]; do
    sleep 1
    i=$((i + 1))
  done
  pkill -KILL -x -u "$(id -u)" gocd 2>/dev/null || true
fi
if [ -n "${DISPLAY:-}${WAYLAND_DISPLAY:-}" ]; then
  nohup gocd --server '{{.Server}}' >/dev/null 2>&1 &
  if [ -n "$running" ]; then
    echo "Go-CloudDrive is updated and starting again."
    exit 0
  fi
  echo "Go-CloudDrive is installed and starting. Sign in from its tray icon"
else
  echo "Go-CloudDrive is installed. Start it from the applications menu (or run: gocd &) and sign in"
fi
echo "with the username and token from your administrator (server: {{.Server}})."
`))

var installPs1 = template.Must(template.New("ps1").Parse(`# Go-CloudDrive client installer for Windows. Installs for the current user; no admin rights needed.
# The download {{.Exe}} is installed as gocd.exe, so autostart and the Start menu entry survive updates.
$ErrorActionPreference = 'Stop'
$base = '{{.Base}}'
$dir = Join-Path $env:LOCALAPPDATA 'Programs\GoCloudDrive'
$exe = Join-Path $dir 'gocd.exe'
New-Item -ItemType Directory -Force $dir | Out-Null
Write-Host "Downloading Go-CloudDrive from $base ..."
curl.exe -fsSL {{.CurlTLS}} -o "$exe.new" "$base/downloads/{{.Exe}}"
if ($LASTEXITCODE -ne 0) { throw "download failed (curl exit code $LASTEXITCODE)" }
# Replace a running copy (an update).
Get-Process gocd -ErrorAction SilentlyContinue | Where-Object { $_.Path -eq $exe } | Stop-Process -Force
Start-Sleep -Milliseconds 500
Move-Item -Force "$exe.new" $exe
$lnk = Join-Path ([Environment]::GetFolderPath('Programs')) 'Go-CloudDrive.lnk'
$s = (New-Object -ComObject WScript.Shell).CreateShortcut($lnk)
$s.TargetPath = $exe
$s.Save()
Start-Process $exe -ArgumentList '--server', '{{.Server}}'
Write-Host "Go-CloudDrive is installed in $dir and is starting."
Write-Host "Sign in with the username and token from your administrator (server: {{.Server}})."
`))

type fileView struct {
	clientFile
	Name     string
	Size     int64
	Modified time.Time
	Missing  bool
}

func (a *Admin) installPage(w http.ResponseWriter, r *http.Request) {
	in := a.Install
	base := in.base(r)
	var files []fileView
	missing := false
	for _, f := range clientFiles {
		v := fileView{clientFile: f}
		if name, st := in.current(f); st != nil {
			v.Name, v.Size, v.Modified = name, st.Size(), st.ModTime()
		} else {
			v.Name, v.Missing, missing = f.Prefix+"dd-mm-yy.nn"+f.Suffix, true, true
		}
		files = append(files, v)
	}
	local := false
	if u, err := url.Parse(base); err == nil {
		h := u.Hostname()
		local = h == "localhost" || strings.HasPrefix(h, "127.") || h == "::1"
	}
	tls := in.curlTLS()
	if tls != "" {
		tls += " "
	}
	var fp []string
	for i := 0; i < len(in.Fingerprint); i += 16 {
		fp = append(fp, strings.ToUpper(in.Fingerprint[i:min(i+16, len(in.Fingerprint))]))
	}
	a.render(w, r, "install", "Install clients", map[string]any{
		"Base":        base,
		"Local":       local,
		"Files":       files,
		"Missing":     missing,
		"ClientsDir":  in.ClientsDir,
		"Fingerprint": strings.Join(fp, " "),
		"Linux":       in.linuxCommand(base),
		"WinPS": fmt.Sprintf(`curl.exe -fsSL %s-o "$env:TEMP\gocd-install.ps1" "%s/install.ps1"; powershell -NoProfile -ExecutionPolicy Bypass -File "$env:TEMP\gocd-install.ps1"`,
			tls, base),
		"WinCmd": fmt.Sprintf(`curl.exe -fsSL %s-o "%%TEMP%%\gocd-install.ps1" "%s/install.ps1" && powershell -NoProfile -ExecutionPolicy Bypass -File "%%TEMP%%\gocd-install.ps1"`,
			tls, base),
	})
}
