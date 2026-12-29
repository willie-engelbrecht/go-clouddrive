# Go-CloudDrive: the full guide

Everything about running and using Go-CloudDrive. For the short version, see
the [README](../README.md).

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
  server never sees the passphrase or any key, so it cannot recover a
  forgotten passphrase. The [recovery key](#recovery-key) can, and a signed-in
  computer can set a new passphrase without the old one (see
  [Changing the passphrase](#changing-the-passphrase)). **Without either, the
  files are lost**: all an admin can do is "Reset keys", which deletes them.
- **Compression**: before encrypting, the client and the Android app compress a
  file with zstd when that saves space (see [Compression](#compression)).
- **Integrity**: the server checks the SHA-256 of every uploaded ciphertext;
  the client checks it again on download and verifies a keyed MAC of the
  plaintext before a file is put in place.
- Paths, sizes and timestamps are stored in plain text so the admin UI can show
  them. Files live in *spaces*: one personal space per user, and one for each
  [shared folder](#shared-folders) and [vault](#vaults). Every space has its own
  key. File and folder names in vaults are encrypted.

The layers of encryption, from your device to the server and its [cloud backup](#backups)
([source](encryption.svg)):

<img src="encryption.png" width="900" alt="Files are encrypted on the computer or phone with your keys, sent over HTTPS, stored encrypted on the server, which has no keys, and encrypted again with the backup key for the cloud backup; database backups on the server are not encrypted again">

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
| `LISTEN_ADDR` | port to listen on, such as `8443` (default), or `host:port` |
| `PUBLIC_URL` | the URL clients use |
| `TLS_CERT`, `TLS_KEY` | PEM files; empty = plain HTTP (testing only) |
| `DEFAULT_VOLUME_PATH` | path of the first storage volume, "Default Volume", created if no volume exists (`/data` in the container) |
| `MAX_TRANSFERS_PER_USER` | parallel transfers per user before the server answers 429 |
| `VERSION_RETENTION_DAYS` | days that earlier versions and deleted files are kept (default 30; 0 = not kept) |
| `BACKUP_DIR` | folder for daily database backups (default: `backups` in the default volume; empty = off) |
| `BACKUP_KEEP` | number of database backups to keep (default 7) |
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
Encrypted files end up in `~/gocd-data`.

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
  to use another folder, which needs the same ownership. It is the first
  storage volume, "Default Volume", and holds the encrypted files, the TLS
  certificate (`tls/`) and the database backups (`backups/`). Servers set up
  before this keep their volume in `vol1/`; nothing moves. To read the folder as a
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
- Update with
  `git pull && podman-compose build && podman-compose down && podman-compose up -d`.
  The build takes minutes while the old server keeps running; if it fails,
  nothing is stopped. Then the swap takes seconds, plus any new migrations.
  `down` is needed: podman-compose `up -d` keeps a running container on its
  old image. Don't start the new container before the old one stops: run only
  one server per database. Your data stays in the data folder. Each update
  leaves the old image behind; remove those with `podman image prune -f`.
  View logs with `podman-compose logs -f`.
- Most of the build time goes into the client installers. When an update
  changes only the server (the server code or the admin UI), keep the
  installers of the current image instead:
  `git pull && GOCD_CLIENTS=keep podman-compose build && podman-compose down && podman-compose up -d`.
  Clients then see no new version, so they don't update. Build them again
  (without `GOCD_CLIENTS=keep`) when the client changed, and for the first
  install, when there is no image to keep them from.

### Run without a container

```sh
go build -o bin/gocd-server ./cmd/server
bin/gocd-server -env .env
```

### Admin web UI

Open `https://<server>:8443/admin/` and sign in with `ADMIN_USER`.

![Admin dashboard: cloud backup, files, stored bytes, compression, data in and out, latency, and charts of bandwidth, latency, files, transfers, stored size and compression](screenshots/admin-dashboard.png)

- **Dashboard** – cloud backup status (snapshots, last backup), files, stored bytes, data in and out, latency,
  and charts for bandwidth, latency, file count and transfers (15 min to 30 days).
  The time range also sets the tiles: data in and out (with uploads and downloads) for that
  range, and the files and stored bytes now with their change in it.
  It updates in place every 2 seconds over server-sent events
  (`/admin/api/stream`). The server stores metrics every 15 seconds, so the
  charts gain a point every 15 seconds (the 1 hour view shows each one).
  The **Device** filter shows one device instead of all: its traffic, latency
  and transfers, and the files of its user. Per-device history starts with
  the server version that added the filter.
  The **Compression** tile and chart show how much space compression saves:
  what the files take on the server against their size before compression,
  and how many files are still waiting to be compressed. The **Stored size** chart
  shows both sizes over time.
- **Users** – create, disable, set read-only, set quota, turn the
  [cloud backup](#which-users-are-backed-up) on or off, reset keys, delete,
  and ask a user for a new encryption passphrase (optionally with
  re-encryption of all files). The column shows a pending request and how many
  files still wait to be re-encrypted.
- **Tokens** – create a sign-in token for a user (shown once), revoke tokens.
- **Devices** (with the client version each one runs), **Volumes**,
  [**Backups**](#backups) and **Transfers** (searchable by file name, with each
  file's size, what was sent for it, and what compression saved).
  A computer or phone that signs in again, also after a reinstall, keeps its
  entry in Devices (the client sends a hash of the computer's or phone's ID);
  signing out removes it from the list.
- **Install clients** – copy-and-paste commands that download and install the
  client on a new computer (see below).

![Users page: create a user; role, status, files, usage, devices and encryption per user](screenshots/admin-users.png)

![Devices page: each signed-in computer and phone with its client version and latency](screenshots/admin-devices.png)

![Transfers page: every upload and download with device, path, size, sent, saved, duration and speed](screenshots/admin-transfers.png)

### Backups

The **Backups** page of the admin UI has two kinds:

- **Cloud backup**: encrypted snapshots of everything, the database and the
  file contents, in a storage bucket, daily or after every change, with
  restore from the admin UI.
- **Database backups on this server**: the database only, on the server's own
  disk. A quick way back after a mistake, but no help if the disk is lost.

<img src="screenshots/admin-backups.png" width="720" alt="Backups page: cloud backup settings and database backups on this server">

#### Cloud backup (Backblaze B2 or other S3 storage)

[Backblaze B2](https://www.backblaze.com/cloud-storage) stores the first 10 GB
for free. To use it:

1. On Backblaze create a **private** bucket. Its page shows the **Endpoint**,
   for example `s3.eu-central-003.backblazeb2.com`.
2. Under **Application Keys** add a key with **Read and Write** access to that
   bucket. The master key does not work with the S3 API.
3. In the admin UI open **Backups**, enter the endpoint, bucket, key ID and
   application key, and press **Test and save**. The server writes, reads and
   deletes a small test file.
4. The page then shows the new **backup key**. Save it in your password
   manager: without it nobody can read the backups, and you need it to
   restore on a new server. **Show backup key** shows it again while the
   server runs.

For another provider choose **Other S3-compatible storage**. The key must be
allowed to list, read, write and delete objects, including old versions.

**When.** *Daily, at a set time* (server time; set `TZ` in `.env`, for example
`TZ=Europe/London`, for local time), *Continuously* (a minute after the
last change, and at most 5 minutes after the first, in the background: clients
never wait for it), or only with **Back up now**. An upload that fails
because of a passing fault of the storage (such as Backblaze B2's "internal
incident") or of the connection is tried again up to 3 times within a minute. A failed
backup is tried again after 15 minutes; the page shows the reason.

**Encryption.** Clients encrypt file contents with the users' keys. The server
encrypts everything again with the backup key before it leaves, including the
database (user names, file names, password hashes). The storage provider sees
only how many files there are and their sizes. The bucket settings and the
backup key are stored in the server's database, but left out of every backup.

**What is kept.** Each file is uploaded once, however many snapshots need it;
an interrupted backup goes on where it stopped. Every backup makes a snapshot.
With **Snapshots to keep** at 7 (to begin with), the 7 newest snapshots are
kept, and also the newest of each of the last 7 days that had a backup, so at
most 14. Older ones are
deleted, with the files no other snapshot needs, for good, including the
hidden versions that B2 otherwise keeps and counts. Do not turn on Object Lock
for the bucket. With a **Storage limit** (10 GB to begin with) a backup that
would go over it fails instead of costing money; it counts this server's
folder only, in units of 10^9 bytes. Give every server its own **folder**: two
servers with the same folder would delete each other's files. A folder made
with another backup key is refused.

#### Which users are backed up

Every user is backed up to begin with. Untick **Cloud backup** for a user on
the **Users** page to leave out their files, for example when they have too
much data for a free 10 GB bucket. This covers their own files and the shared
folders and vaults they own, which also count towards their quota. A shared
folder owned by someone else is still backed up when this user puts files in
it. The **Storage limit** then counts only the users who are backed up.

The database in each snapshot still lists everyone, so only the file contents
are left out. Their files already in the bucket are deleted when the last
snapshot that needs them is removed. Ticking the box again uploads their files
with the next backup.

A restore of such a user's files restores nothing, and says how many files were
not in the backup. After **Restore the whole server**, the server knows their
files but has no contents for them, so they can't be downloaded. Their
computers still have their own copies, so keep a backup of those another way.

#### How snapshots work

Everything a restore needs is in the bucket. The server's own database keeps
only the backup settings and a summary of the last backup for the Backups page.
That's why a new, empty server can restore from the bucket and the backup key
alone. Below the folder, each object is encrypted with the backup key:

```
key-check                         shows which backup key the folder was made with
files/1/74/46/7446cc5c…           one object per stored file, named by its blob ID
files/1/a0/3f/a03f91be…
…
snapshots/20261220-213515/
    database.enc                  the whole server database at that moment
    files.enc                     the files/… objects this snapshot needs
snapshots/20261220-214129/
    database.enc
    files.enc
```

**One copy per file.** A stored file never changes. An edited file is uploaded
by the client as new content, and the server stores it as a new blob with a new
ID. The old blob stays, for version history. So `files/…/7446cc5c…` holds the
same bytes in every snapshot that lists it. A backup uploads only the blobs the
bucket doesn't have yet, and all snapshots share the rest.

**A restore** reads `database.enc` of the chosen snapshot. It's a full copy of
the database at that moment: users, spaces, vault keys, and the `files` table.
That table maps each path to its blob ID, size and key version.

- **Restore files** takes the rows for the chosen user, folder or vault. For
  each one it downloads `files/…/<blob ID>`, removes the backup encryption, and
  stores the blob on a volume. Then it adds the files to the `Restore
  dd-mm-yyyy` folder, or to the vault copy.
- **Restore the whole server** loads `database.enc` as the server's database,
  then downloads every blob it refers to.

**Removing old snapshots.** The server reads `files.enc` of every snapshot it
keeps, and deletes the blobs none of them list. A blob is deleted only when no
kept snapshot needs it any more.

Without the backup key, nothing in the bucket can be read, not even by you.
Keep it somewhere safe.

#### Restore from the cloud

**Backups** → **Restore…** offers three kinds:

- **Restore files.** Choose a snapshot and press **Show**; the page lists
  what it holds and where each one would go. Choose a user (or shared
  folder) and optionally a folder in it. The files as they were then are
  copied into a new folder `Restore dd-mm-yyyy` in the same place, and the
  user's devices download them like any new files. Nothing existing changes.
  The server removes the backup encryption but cannot read the files: they
  stay encrypted with the users' keys until their devices open them.
  - A **vault** comes back whole as a second vault, `Name (restored
    dd-mm-yyyy)`, because its file names are encrypted. It opens with the
    vault's current password and with each member's recovery key. If the
    vault was deleted, it opens with the password it had then.
  - A **shared folder** that was deleted also comes back as a new shared
    folder `Name (restored dd-mm-yyyy)`.
  - In both cases, members who have since been deleted as users don't get
    the copy. If the vault still exists, its current members get it.
- **Fetch missing files.** After a lost disk: fetches every stored file the
  database knows but the volumes lack.
- **Restore the whole server.** On a new, empty server (no files yet): enter
  the bucket settings *and the backup key* on **Backups**, choose
  **Only when I press Back up now**, and save. Then restore a snapshot here.
  It replaces the database and fetches all files. Sign in with an
  administrator account of the restored server, set the schedule again, and
  sign out and in on every client (local files are kept; the client uploads
  what changed after the snapshot). An empty server never backs up over
  backups that have files, unless you press **Back up now**.

#### Database backups on the server

The server writes the database to `BACKUP_DIR` as a gzipped SQL file once a
day and keeps the newest `BACKUP_KEEP` files. The page lists them, downloads
them, and has a **Back up now** button. A backup contains wrapped keys and
password hashes: keep it private.

If you use these instead of the cloud backup, also copy them and the volume
folders to another machine: the database backup first and the volumes after
it. Files uploaded in between are then extra, not missing.

#### Restore a database backup from the server's disk

1. Stop the server.
2. Load it into an empty database:
   `gunzip -c gocd-db-YYYYMMDD-HHMMSS.sql.gz | mysql -h HOST -u USER -p DB_NAME`
3. Start the server. If the volumes were lost too, use **Fetch missing files**
   on the **Restore** page (with a cloud backup), or put back a copy of them.
4. On every client sign out and in again (local files are kept).

The daily clean-up removes stored files the restored database does not know,
so do step 4 from the computers that have the newest files.

## Client

### Install from the server

The container image contains the Windows client
(`go-clouddrive-dd-mm-yy.nn.exe`), a Fedora RPM
(`go-clouddrive-dd-mm-yy.nn.x86_64.rpm`) and a Debian / Ubuntu package
(`go-clouddrive-dd-mm-yy.nn_amd64.deb`, for Ubuntu 22.04+ and Debian 12+); see
[Versions](#versions).
The server offers them at `/downloads/`, with install scripts at `/install.sh` and
`/install.ps1`. Downloads need no sign-in. The **Install clients** page shows the
exact commands for your server. For a server with a self-signed certificate
they look like this:

```sh
# Linux: Fedora / RHEL, Debian / Ubuntu
curl -fsSL -k --pinnedpubkey sha256//<pin> 'https://cloud.example.com:8443/install.sh' | sh
```

```bat
:: Windows (Command Prompt)
curl.exe -fsSL -k --pinnedpubkey sha256//<pin> -o "%TEMP%\gocd-install.ps1" "https://cloud.example.com:8443/install.ps1" && powershell -NoProfile -ExecutionPolicy Bypass -File "%TEMP%\gocd-install.ps1"
```

`--pinnedpubkey` makes curl accept only this server's key, so `-k` does not
turn off verification. The Linux script installs the RPM with `dnf` on Fedora /
RHEL, or the .deb with `apt` on Debian / Ubuntu; either adds the app to the
menu. The Windows script installs into
`%LOCALAPPDATA%\Programs\GoCloudDrive` as `gocd.exe` (no admin rights; the
name stays the same across updates, so autostart keeps working), adds a Start
menu entry and starts the client. Clients update themselves (see [Updates](#updates)); running the same command again also updates. Set
`PUBLIC_URL` to the address other computers use, or the commands will point at
`localhost`.

Outside a container, build the installers on Fedora with
`deploy/build-clients.sh`, and the .deb on Ubuntu 22.04 with
`deploy/build-deb.sh` (the scripts list the packages they need). The .deb is
built on the oldest release it supports because the client needs at least the
glibc it was built with.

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
Inside the RPM and the .deb the version is `yy.mm.dd.nn`, because `dnf` and
`apt` must see later builds as newer.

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
- **Linux**: installing a package needs root, so the client shows
  **Update available** in its tray menu with the command to run. The command
  installs the RPM or the .deb, stops the running client (as its tray Quit does) and
  starts the new version.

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
   on the server before trusting it. If the server's certificate changes
   later (for example after the server was reinstalled), the client stops
   syncing and asks once whether to trust the new certificate. If you cancel,
   it asks again the next time it starts; until you trust it, nothing is
   sent to the server.
3. Choose a passphrase and store the recovery key that is shown. On every
   other computer, enter the same passphrase.
4. Put files in the sync folder (on Windows: Go-CloudDrive in Explorer's
   navigation pane).

![Sign in window: server, username, token and sync folder](screenshots/desktop-sign-in.png)

The tray icon shows the state: synced, syncing, paused, offline or error.
The menu has Start, Stop, Pause/Resume, Sync now, **Transfer history**
(each upload and download with size, speed and time), **Performance** (speed,
latency and total charts), **Shared folders**, **Vaults**, **Restore files**,
**Settings** (folder, synced folders, parallel transfers, speed limits, vault
locking, start at sign-in, passphrase, recovery key) and Sign in/Sign out. Signing out keeps your local
files.

![Transfer history window](screenshots/desktop-history.png)

![Performance window: speed, totals and latency charts](screenshots/desktop-performance.png)

![Settings window](screenshots/desktop-settings.png)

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

### Restoring files

The server keeps earlier versions of changed files and all deleted files for
30 days (`VERSION_RETENTION_DAYS`). They do not count towards the quota, but
they do use disk space. Tray menu → **Restore files…**:

- **Deleted files**: search by name and press **Restore**. The file returns to
  its old folder. **Delete forever** removes it and its earlier versions from
  the server at once.
- **Earlier versions**: choose a file in the sync folder and restore one of its
  earlier versions. The current content becomes a version itself, so a restore
  can be undone.

The restored file then syncs to all computers.

### Ignoring files

Create a file `.gocdignore` at the top of the sync folder, with one pattern per
line:

```
# any file or folder with such a name, at any depth
*.log
node_modules
# only at the top of the sync folder
/out
# a path from the top; * does not match a /
docs/*.pdf
```

There is no `!` to make exceptions. The file syncs, so the same rules hold on
all your computers. A shared folder can have its own `.gocdignore`. Files that
were uploaded before a rule existed stay on the server, but no longer sync.
When a rule is removed, the files it covered sync again.

Always ignored: `*.tmp`, `desktop.ini`, `Thumbs.db`, `.DS_Store`, and the lock
files of Office (`~$…`) and LibreOffice (`.~lock.…`).

### Choosing folders

**Settings → Choose folders…** selects which top-level folders sync to this
computer. Unticking one removes its local copies, but not files with changes
that were not synced yet. Nothing is deleted on the server or on other
computers. Ticking it again downloads the folder.

### Speed limits and large files

**Settings** has an upload and a download limit in KB/s, for all transfers
together; they apply at once. Files over 8 MB upload in pieces of 4 MB: after a
dropped connection or a server restart, the upload goes on from the last piece
received. The server drops an unfinished upload after a day.

### Compression

Files are compressed with [zstd](https://facebook.github.io/zstd/) before they
are encrypted, which saves space on the server and time on the network. Whether
a file is worth compressing is judged by its first 1 MB: if that shrinks by less
than 3% (photos, videos and archives usually do), the file is stored as it is.
A compressed file is marked in its encrypted header (`GCD2` in place of
`GCD1`). That mark is authenticated with the rest of the header, so it cannot be
changed without the file being refused. The server records for every file
whether it was compressed, stored as it is, or uploaded before compression
existed.

Files uploaded before compression, and files from clients of an older version,
are compressed later. A signed-in computer looks for them every 5 minutes and
does one at a time: download, decrypt, compress, encrypt, upload. This is the same
streaming as re-encryption, so no plaintext reaches the disk. The file keeps its
content, so no version is added, and other computers do not download it again.
Only the current files are compressed: earlier versions and the trash keep
the size they had. Expect each such file to be downloaded and uploaded once
after the upgrade.

**History** in the tray shows each file's size, what was sent, and what
compression saved.

### Shared folders

Tray menu → **Shared folders…** creates a shared folder and invites other users
of the same server by username, as *can edit* or *can view*. Inviting a member
again changes the role. The folder appears in the sync folder as
`Shared/<name>` for everyone; if you already have a folder there, the shared one
gets a number after its name and yours is left alone. It uses the quota of its
owner.

- Each shared folder has its own key, which the owner's client encrypts for
  each member's public key. The server cannot read it.
- A user can be invited once they have a key pair. New accounts get one at the
  first sign-in, older ones when they create a recovery key.
- If you delete a whole shared folder on your computer, it is downloaded again.
  Deleting files *in* it deletes them for everyone; **Restore files** brings
  them back.
- When someone leaves or is removed, their copy moves out of the sync folder to
  `<sync folder> - no longer shared`. They lose access to the server's copy, but
  keep what they already downloaded. The folder's key does not change.
- The owner can delete a shared folder only when it has no files left.
- "Re-encrypt all my files" covers your own files, not shared folders.
- Deleting a user, or resetting their keys, also deletes the folders they own.

The client gets a member's public key from the server and does not verify it
independently. A malicious server could hand out its own key at the moment you
invite someone, and so read that folder.

### Vaults

A vault is a folder with its own password. Tray menu → **Vaults…** creates one.
While it is locked its files are not on your computer: they exist only
encrypted on the server. Unlocking downloads them to `Vaults/<name>` in the sync
folder, where they sync like any other files.

![Vaults window: a locked vault and an unlocked vault shared with you](screenshots/desktop-vaults.png)

- **Unlock** with the password or your recovery key, in the **Vaults** window.
  On Windows you can also double-click the shortcut `Vaults\<name> (locked)`,
  which stands in for a locked vault. Unlocking needs the server.
- **Lock** from the same window, or with **Lock vaults now** in the tray menu.
  Vaults also lock when you quit or sign out; on Windows when the screen locks,
  or when the computer was not used for 15 minutes; on Linux 15 minutes after
  unlocking. **Settings → Lock vaults after** changes the time. After a crash or
  shutdown they are locked at the next start.
- Locking first uploads what changed, for up to a minute (10 seconds when
  quitting), then removes the local files. A file that could not be uploaded, or
  that a program has open, stays in `Vaults/<name>` in readable form, and you are
  told so. Unlock the vault again to sync it.
- **Sharing**: **Share…** invites other users, like a
  [shared folder](#shared-folders). They also need the vault's password, which you
  have to tell them yourself. Only the owner can change it.
- **Recovery key**: it opens every vault of your account, also those shared with
  you. After you make a *new* recovery key, unlock each vault once with its
  password; until then only the previous recovery key opens it. An account whose
  recovery key was made before vaults existed needs a new one first.

What a vault does not do:

- While it is unlocked, anything that runs under your account can read it.
  Windows may keep traces, such as thumbnails or "recent files", and deleted
  files can sometimes be recovered from a disk. Use disk encryption (BitLocker,
  LUKS) against theft of the computer.
- The server still sees the vault's own name, the folder structure, and sizes
  and times of the files. It also sees when two files have the same name.
- Moving existing files into a vault leaves their old copies in the trash for 30
  days. Remove them with **Restore files… → Deleted files → Delete forever**
  (the owner only). Database and volume backups are not changed by that.
- A new password does not change the vault's key. It keeps out people who only
  knew the old password, not someone who had the vault open and kept the key.
- Names take about a third more room when encrypted, so the server's limit of 1024
  characters per path is reached at roughly 600 to 700.

The vault's key is encrypted with an Argon2id key from its password, and the
result is sealed to each member's public key. The server and its backups
therefore cannot be used to guess a weak password, and the passphrase alone
does not open a vault.

### Recovery key

The recovery key is shown once, when you first sign in. Print it or keep it in
a password manager. If you forget the passphrase, type the recovery key where
the passphrase is asked; the client then asks for a new passphrase. Changing
the passphrase also makes a new recovery key, and the old one stops working.
**Settings → New recovery key…** (or `gocd recovery-key`) makes one at any time,
also for accounts that have none. The **Users** page shows who has one.

Anyone with the recovery key *and* a sign-in token can read your files.

### Command line

```
gocd [--config-dir DIR] [gui]                 tray app (default)
gocd [--config-dir DIR] gui --show history|perf|settings|login
gocd [--config-dir DIR] login --server URL --user NAME --token TOKEN [--sync-dir DIR] [--trust-cert]
gocd [--config-dir DIR] run --headless        sync without a GUI
gocd [--config-dir DIR] status
gocd [--config-dir DIR] logout
gocd [--config-dir DIR] change-passphrase [--reencrypt]
gocd [--config-dir DIR] recovery-key          make a new recovery key
gocd [--config-dir DIR] open-vault ID         ask for a vault's password in the tray app
```

The passphrase is read from the terminal, or from `GOCD_PASSPHRASE`.
Configuration lives in the OS config dir (`%AppData%\GoCloudDrive`,
`~/.config/GoCloudDrive`). Secrets go into the OS keyring when one is available
(`GOCD_NO_KEYRING=1` uses a 0600 file instead). `status` reads the local
database, so it only works while no client is running for that config dir.
Vaults stay locked in headless mode.

### Changing the passphrase

**Settings → Change passphrase…** (or `gocd change-passphrase`)
sets a new passphrase from a computer that is signed in. The old passphrase is
not needed, because that computer already holds the keys. This is also the fix
when another computer does not accept the passphrase: change it on a computer
that works, then use the new one. A new master key replaces the old one, and
the server only ever sees keys wrapped with the new passphrase.

With **Also re-encrypt all my files** (`--reencrypt`) your personal space also
gets a new key. New uploads use it at once. Every running client that has the new key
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

## Android app

**Cloud Drive** (in [mobile/](../mobile/README.md)) works like Google Drive: files
stay on the server, and you choose which files and folders to keep on the
phone. It needs a server with migration `0008` (pairing codes) and an account
whose passphrase was set on a computer; setting up the account, the recovery
key, the passphrase and who a folder is shared with stays on the computers.
The app reads and writes [compressed](#compression) files. Versions of the app
from before compression cannot open them, so update the app with the server.

### Connect

On a signed-in computer choose **Connect a phone…** in the tray menu. In the
app choose **Scan QR code** and point the camera at the code. The QR code holds
the server address, your user name, the server's certificate fingerprint and
a code that works once, for 5 minutes; it does not hold your passphrase, which
you then type on the phone. Without a computer at hand, enter the server, user
name and a token from the admin UI and choose **Sign in**; the app shows the
certificate fingerprint to confirm.

<img src="screenshots/android-signin.png" width="240" alt="Sign in to Cloud Drive: Scan QR code, or enter the server, user name and token">

### Use

- **Home** shows your files in a grid with previews; **Starred** the files you
  starred (stars stay on the phone); **Shared** your shared folders and vaults.
- Sort by name, date or size, and filter by folders, images, videos, documents
  or audio.
- Tap a file to open it in another app. Hold it for Add star, Make available
  offline, Send a copy, Rename and Delete.
- **+** uploads files from the phone (**Upload files**), makes a folder or takes a photo.
- Other apps save into Cloud Drive through **Share** and through the system's
  file picker (Cloud Drive appears next to Downloads).
- Tap a locked vault to unlock it with its password or the recovery key. Vaults
  lock again a few minutes after you leave the app (see Settings).
- **App lock** (Settings, off by default): opening the app then needs your
  fingerprint or face, or the phone's screen lock; also when you come back to
  it after more than a minute. The system's file picker still lists Cloud Drive
  while the app is locked.

| Files with previews | Hold a file | **+** button |
|:-:|:-:|:-:|
| <img src="screenshots/android-photos.png" width="240" alt="Photos folder in a grid with previews"> | <img src="screenshots/android-actions.png" width="240" alt="File actions: Open, Add star, Make available offline, Send a copy, Rename, Delete"> | <img src="screenshots/android-add.png" width="240" alt="Upload files, New folder, Camera"> |

| Shared folders and vaults | An unlocked vault | Settings |
|:-:|:-:|:-:|
| <img src="screenshots/android-shared.png" width="240" alt="Shared tab: a locked vault and a shared folder"> | <img src="screenshots/android-vault.png" width="240" alt="Files in an unlocked vault"> | <img src="screenshots/android-settings.png" width="240" alt="Settings: server, sign out, network and battery, vaults"> |

Files are decrypted only on the phone. Offline copies stay encrypted on disk
and are decrypted when you open them; decrypted files are deleted when vaults
lock and when the app starts.

### Battery and data

The app keeps no connection open in the background: it listens for changes
only while it is on screen. Offline files are updated by a background job
every 6 hours (setting), only when the battery is not low and by default only
on Wi-Fi. A preview needs the file to be downloaded once, so previews are made
only for images, videos and PDFs, by default only on Wi-Fi, and then kept.
Uploads wait for a network and continue after the app closes. The app sends
no usage or performance data.

## Development

```sh
go vet ./...
GOCD_TEST_ENV=path/to/test.env go test ./... -count=1
```

The server and end-to-end tests need MySQL. They read the env file named by
`GOCD_TEST_ENV` (default: the repository's `.env`) and are skipped if it does
not exist. `internal/client/e2e_test.go` runs a real server and two
clients and checks bulk copy, edits, renames, deletes and conflicts.
[TESTING.md](../TESTING.md) lists the tests per feature and has manual test plans.
`go run ./cmd/iconsgen` regenerates all icons from `assets/icon.svg`. From 10
to 31 December, by each computer's local date, the logo, the desktop window
icons and the tray icons wear a Christmas hat (`assets/logo-xmas.svg`); the
favicon stays as it is.

## License

Go-CloudDrive is licensed under the Apache License 2.0. See
[LICENSE.txt](../LICENSE.txt) for the full text.
