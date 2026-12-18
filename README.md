# Go-CloudDrive

A self-hosted file sync service: a Go server with an admin web UI, and a desktop
client (Windows, Linux, macOS) that keeps a local folder in sync across computers.
File contents are encrypted on the client; the server only stores ciphertext.

## How it works

- **Server** (`cmd/server`): REST + WebSocket API for clients, admin web UI at
  `/admin/`, MySQL for users, devices, tokens and file metadata, and one or more
  storage volumes (directories) for encrypted blobs.
- **Client** (`cmd/client`): tray app (Fyne). It syncs `~/GoCloudDrive` (or a
  folder you choose). On Windows that folder appears as Go-CloudDrive in
  Explorer, with a green tick or blue sync arrows on every file and folder.
  Changes are picked up by a file watcher and uploaded in parallel; other clients
  are told over a WebSocket and download straight away.
- **Encryption**: on the first sign-in the user picks a passphrase. A random
  master key is wrapped with an Argon2id key from that passphrase; every file
  gets its own key and is encrypted with AES-256-GCM in 1 MiB chunks. The
  server never sees the passphrase or any key, so **a forgotten passphrase
  cannot be recovered** (an admin can only "Reset keys", which makes the
  existing files unreadable). A signed-in computer can set a new passphrase
  without the old one, though, and can also re-encrypt every file with new
  keys (see [Changing the passphrase](#changing-the-passphrase)).
- **Integrity**: the server checks the SHA-256 of every uploaded ciphertext;
  the client checks it again on download and verifies a keyed MAC of the
  plaintext before a file is put in place.
- Paths, sizes and timestamps are stored in plain text so the admin UI can show
  them. Files live in *spaces* (today: one personal space per user) so that
  sharing can be added later without re-encrypting anything.

## Server

### Configuration

Copy `.env.example` to `.env` and fill it in. The MySQL user needs rights to
create tables in `DB_NAME` (migrations run at start-up), and to create and drop
`DB_TEST_NAME*` databases if you run the integration tests.

| Key | Meaning |
|---|---|
| `DB_HOST`, `DB_PORT`, `DB_USER`, `DB_PASSWORD`, `DB_NAME` | MySQL connection |
| `DB_TEST_NAME` | prefix for throw-away test databases |
| `ADMIN_USER`, `ADMIN_PASSWORD` | admin account created on first start |
| `LISTEN_ADDR` | default `:8443` |
| `PUBLIC_URL` | the URL clients use |
| `TLS_CERT`, `TLS_KEY` | PEM files; empty = plain HTTP (testing only) |
| `DEFAULT_VOLUME_PATH` | first storage volume, created if no volume exists |
| `MAX_TRANSFERS_PER_USER` | parallel transfers per user before the server answers 429 |
| `CLIENTS_DIR` | folder with the client installers (default `dist/clients`; the container sets its own) |

### Run in a container (podman)

From the repository root on Linux (or a WSL distro):

```sh
deploy/run-dev.sh .env
```

The script builds the image from `deploy/Containerfile`, creates
`~/gocd-data` (override with `DATA_DIR=`), mounts it at `/data`, generates a
self-signed certificate in `~/gocd-data/tls` (skip with `NO_TLS=1`), starts the
container `gocd-server` with `--network=host` and waits for the health check.
Blobs end up in `~/gocd-data/vol1`.

To add more storage, mount another host directory into the container (for
example `-v /srv/disk2:/data/vol2:Z`) and add `/data/vol2` on the **Volumes**
page. New uploads go to the active volume with the most free space.

### Run with podman-compose (any host)

`Dockerfile` builds a Debian-based image (`debian:latest`) that includes the
client installers. `compose.yaml` runs it. On the host:

```sh
git clone https://github.com/willie-engelbrecht/go-clouddrive.git
cd go-clouddrive
cp .env.example .env        # MySQL, admin account, PUBLIC_URL=https://<this host>:8443

# Data folder, owned by the container's user (uid 65532). Rootless podman:
sudo mkdir -p /opt/go-clouddrive/data
sudo chown "$USER": /opt/go-clouddrive/data
podman unshare chown 65532:65532 /opt/go-clouddrive/data
# (podman as root instead: sudo chown 65532:65532 /opt/go-clouddrive/data)

podman-compose up -d --build
```

- The first build takes several minutes, because it compiles the Windows and
  Linux clients.
- The server listens on port 8443 on all host addresses. Set `GOCD_BIND` in
  `.env` to listen on one address only (for example `GOCD_BIND=100.108.27.102`),
  and `GOCD_PORT` to use a different host port. Because these settings live in
  `.env`, `compose.yaml` needs no local edits and `git pull` won't conflict. Open the port in the host firewall
  (`sudo firewall-cmd --add-port=8443/tcp --permanent && sudo firewall-cmd --reload`).
- Data lives in `/opt/go-clouddrive/data` on the host. Set `GOCD_DATA_DIR`
  to use another folder, which needs the same ownership. Encrypted file blobs
  are in `vol1/` and the TLS certificate in `tls/`. To read the folder as a
  rootless user, use `podman unshare ls …`.
- Run only one server per database. Once a day the server deletes blob files
  its database does not know (older than an hour) and leftover upload files
  in `tmp/` (older than a day). If most files on a volume are unknown, it
  assumes the volume belongs to another database and deletes nothing there.
- On first start the container creates a self-signed certificate for
  `localhost`, the host in `PUBLIC_URL`, and any names or addresses in
  `TLS_HOSTS` (comma-separated). To use your own certificate, put
  `server.crt` and `server.key` in the data folder's `tls/` before the first
  start.
- `DB_HOST` must be reachable from inside the container. For a MySQL server
  on the same host, use the host's IP or `host.containers.internal`, not
  `localhost`.
- Update with `git pull && podman-compose down && podman-compose up -d --build`.
  `down` is needed: podman-compose `up -d --build` builds the new image but
  keeps the running container on the old one. Your data stays in the data
  folder. View logs with `podman-compose logs -f`.

### Run without a container

```sh
go build -o bin/gocd-server ./cmd/server
bin/gocd-server -env .env
```

### Admin web UI

Open `https://<server>:8443/admin/` and sign in with `ADMIN_USER`.

- **Dashboard** – users, files, stored bytes, total data in and out, latency,
  and charts for bandwidth, latency, file count and transfers (1 h to 30 days).
  It updates in place every 2 seconds over server-sent events
  (`/admin/api/stream`). The server stores metrics every 15 seconds, so the
  charts gain a point every 15 seconds (the 1 hour view shows each one).
  The **Device** filter shows one device instead of all: its traffic, latency
  and transfers, and the files of its user. Per-device history starts with
  the server version that added the filter.
- **Users** – create, disable, set read-only, set quota, reset keys, delete,
  and ask a user for a new encryption passphrase (optionally with
  re-encryption of all files). The column shows a pending request and how many
  files still wait to be re-encrypted.
- **Tokens** – create a sign-in token for a user (shown once), revoke tokens.
- **Devices** (with the client version each one runs), **Volumes** and
  **Transfers** (searchable by file name).
- **Install clients** – copy-and-paste commands that download and install the
  client on a new computer (see below).

## Client

### Install from the server

The container image contains the Windows client
(`go-clouddrive-dd-mm-yy.nn.exe`) and a Fedora RPM
(`go-clouddrive-dd-mm-yy.nn.x86_64.rpm`); see [Versions](#versions).
The server offers them at `/downloads/`, with install scripts at `/install.sh` and
`/install.ps1`. Downloads need no sign-in. The **Install clients** page shows the
exact commands for your server. For a server with a self-signed certificate
they look like this:

```sh
# Fedora / RHEL
curl -fsSL -k --pinnedpubkey sha256//<pin> 'https://cloud.example.com:8443/install.sh' | sh
```

```powershell
# Windows (PowerShell)
curl.exe -fsSL -k --pinnedpubkey sha256//<pin> -o "$env:TEMP\gocd-install.ps1" "https://cloud.example.com:8443/install.ps1"; powershell -NoProfile -ExecutionPolicy Bypass -File "$env:TEMP\gocd-install.ps1"
```

`--pinnedpubkey` makes curl accept only this server's key, so `-k` does not
turn off verification. The Fedora script installs the RPM with `dnf`, which
adds the app to the menu. The Windows script installs into
`%LOCALAPPDATA%\Programs\GoCloudDrive` as `gocd.exe` (no admin rights; the
name stays the same across updates, so autostart keeps working), adds a Start
menu entry and starts the client. Clients update themselves (see [Updates](#updates)); running the same command again also updates. Set
`PUBLIC_URL` to the address other computers use, or the commands will point at
`localhost`.

Outside a container, build the installers on Fedora with
`deploy/build-clients.sh` (the script lists the packages it needs).

### Versions

Every build is numbered `dd-mm-yy.nn`: the build date (UTC) and the number of
the build on that day, for example `18-12-26.02` for the second build on
18 December 2026. The server and the installers built with it share the
number. The admin UI shows the server's version at the bottom of the menu, the
**Devices** page shows the version each client runs, and the client shows its
own at the bottom of its tray menu.

`deploy/version.sh` counts the builds. The container build keeps the count in
a build cache (`id=gocd-buildno`) and only takes a new number when the sources
changed; `deploy/build-clients.sh` run by hand keeps it in `dist/.buildno`.
Inside the RPM the version is `yy.mm.dd.nn`, because `dnf` must see later
builds as newer.

A plain `go build` is version `dev`. To set one:

```sh
go build -ldflags "-X go-clouddrive/internal/shared/version.Version=18-12-26.01" ./cmd/server
```

### Updates

Clients keep themselves up to date. A minute after starting, and then every
hour, a signed-in client asks the server which installer it has
(`GET /api/v1/client-update?os=windows|linux`). If that version differs from
its own, it updates; "differs" rather than "newer", so deploying an older
build rolls clients back.

- **Windows**: the client downloads the new exe next to itself, checks its
  size and SHA-256, waits until no transfer is running, stops syncing,
  renames itself to `gocd.exe.old`, puts the new exe in its place and starts
  it. Once the new version is up it writes `update-ok` in the config folder
  and deletes `gocd.exe.old`. If it does not come up within 30 seconds, the
  old version is put back and started again, and that version is not tried
  again. Only the installed copy
  (`%LOCALAPPDATA%\Programs\GoCloudDrive\gocd.exe`) updates itself; `dev`
  builds never do.
- **Linux**: installing an RPM needs root, so the client shows
  **Update available** in its tray menu with the command to run.

Turn it off per computer in the client's **Settings** ("Install new
versions automatically" / "Tell me when a new version is available").

Auto-update means whoever controls the server can push client code, and a
malicious client could leak the encryption key. File encryption protects
your files from the server's storage, not from a server that ships its own
clients. If that matters to you, turn automatic updates off.

### Build

Fyne needs cgo and a C compiler.

**Windows** (MinGW-w64 / TDM-GCC on `PATH`):

```sh
go build -ldflags "-s -w -H windowsgui" -o bin/gocd.exe ./cmd/client
```

`-s -w` is required with TDM-GCC 10.x: without it the resulting exe does not
start ("not a valid application"). The icon and version info come from
`cmd/client/rsrc_windows_*.syso`. To regenerate them, run this in `cmd/client`:

```sh
go install github.com/tc-hib/go-winres@latest
go-winres simply --icon ../../assets/icon.ico --manifest gui --product-name Go-CloudDrive \
  --file-description "Go-CloudDrive client" --product-version 0.1.0 --file-version 0.1.0 \
  --original-filename gocd.exe
```

**Linux** (Fedora package names):

```sh
sudo dnf install golang gcc libX11-devel libXcursor-devel libXrandr-devel \
  libXinerama-devel libXi-devel libXxf86vm-devel mesa-libGL-devel libxkbcommon-devel wayland-devel
go build -o bin/gocd ./cmd/client
```

**macOS**: `go build -o bin/gocd ./cmd/client` with the Xcode command-line
tools installed (not tested yet).

### Use

1. In the admin UI create a user and then a token for that user.
2. Start the client. Choose **Sign in…** in the tray menu and enter the
   server URL, the username and the token. For a self-signed certificate the
   client shows its fingerprint. Compare it with
   `openssl x509 -in ~/gocd-data/tls/server.crt -noout -fingerprint -sha256`
   on the server before trusting it.
3. Choose a passphrase. On every other computer, enter the same passphrase.
4. Put files in the sync folder (on Windows: Go-CloudDrive in Explorer's
   navigation pane).

The tray icon shows the state: synced, syncing, paused, offline or error.
The menu has Start, Stop, Pause/Resume, Sync now, **Transfer history**
(each upload and download with size, speed and time), **Performance** (speed,
latency and total charts), **Settings** (folder, parallel
transfers, start at sign-in) and Sign in/Sign out. Signing out keeps your local
files.

On Windows the sync folder is registered with the Cloud Files API (the
mechanism OneDrive and Dropbox use; no admin rights needed). Explorer then
lists it as Go-CloudDrive in the navigation pane and shows each item's state:
a green tick when it is on the server, blue arrows while it waits to upload.
The icons show while the client runs, and only through the folder itself:
older versions mapped the folder to a drive letter with `subst`, which Explorer
cannot show the state on, so that letter is removed. Files always stay fully
on this computer (there are no online-only files). Signing out removes the
registration and keeps the files. "Start at sign-in" uses the
`HKCU\…\Run` key on Windows, `~/.config/autostart` on Linux and a LaunchAgent
on macOS.

Linux note: the tray icon needs a StatusNotifier host. On GNOME install the
"AppIndicator and KStatusNotifierItem Support" extension. Without one, the client
still syncs, but there is no tray menu.

### Command line

```
gocd [--config-dir DIR] [gui]                 tray app (default)
gocd [--config-dir DIR] gui --show history|perf|settings|login
gocd [--config-dir DIR] login --server URL --user NAME --token TOKEN [--sync-dir DIR] [--trust-cert]
gocd [--config-dir DIR] run --headless        sync without a GUI
gocd [--config-dir DIR] status
gocd [--config-dir DIR] logout
gocd [--config-dir DIR] change-passphrase [--reencrypt]
```

The passphrase is read from the terminal, or from `GOCD_PASSPHRASE`.
Configuration lives in the OS config dir (`%AppData%\GoCloudDrive`,
`~/.config/GoCloudDrive`). Secrets go into the OS keyring when one is available
(`GOCD_NO_KEYRING=1` uses a 0600 file instead). `status` reads the local
database, so it only works while no client is running for that config dir.

### Changing the passphrase

**Settings → Change encryption passphrase…** (or `gocd change-passphrase`)
sets a new passphrase from a computer that is signed in. The old passphrase is
not needed, because that computer already holds the keys. This is also the fix
when another computer does not accept the passphrase: change it on a computer
that works, then use the new one. A new master key replaces the old one, and
the server only ever sees keys wrapped with the new passphrase.

With **Also re-encrypt all my files** (`--reencrypt`) each space also gets a
new key. New uploads use it at once. Every running client that has the new key
then works through the older files in the background: download, decrypt,
encrypt with the new key, upload. This is streamed, so no plaintext is written
to disk, and the tray shows "Re-encrypting files…". A file changed meanwhile
is skipped, because its new version already uses the new key. Each file
records the key version that encrypted it. The server keeps old key versions
while any file still uses them and drops them hourly once none does.

Other computers notice within 30 seconds. If they now need a key they lack,
they ask for the new passphrase and carry on; files that were only
re-encrypted are recognised by their content and not downloaded again.

An administrator can ask for a change on the **Users** page. The user's
signed-in computer then opens the change window (at most once an hour). The
server never does the change itself, because it has no keys.

### Conflicts

If a file was changed on two computers before they synced, both versions are
kept. The one that lost is renamed `name (conflict <computer> <date>).ext`. An
edit beats a delete.

## Development

```sh
go vet ./...
GOCD_TEST_ENV=path/to/test.env go test ./... -count=1
```

The server and end-to-end tests need MySQL. They read the env file named by
`GOCD_TEST_ENV` (default: the repository's `.env`) and are skipped if it does
not exist. `internal/client/e2e_test.go` runs a real server and two
clients and checks bulk copy, edits, renames, deletes and conflicts.
`go run ./cmd/iconsgen` regenerates all icons from `assets/icon.svg`.
