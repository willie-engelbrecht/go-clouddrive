# Go-CloudDrive

A self-hosted, end-to-end encrypted alternative to Dropbox or Google Drive. It has a Go server
with an admin web UI, desktop clients for Windows and Linux that keep a folder
in sync, and an Android app. Files are encrypted on your devices, so the server
only ever stores ciphertext.

![Admin dashboard](docs/screenshots/admin-dashboard.png)

## Features

- **End-to-end encryption.** AES-256-GCM with a key per file and an Argon2id
  passphrase. The server never sees a key. A recovery key lets you back in if
  you forget the passphrase.
- **Desktop sync** for Windows and Linux, from the tray. On Windows the folder
  shows in Explorer with sync status icons. Changes reach other computers
  straight away over a WebSocket.
- **Android app** that works like Google Drive. Files stay online and you
  choose what to keep offline. It has previews, stars, a share target and a
  system file picker, and signs in by scanning a QR code.
- **Shared folders** with "can edit" or "can view" members, each with its own
  key.
- **Vaults**: password-protected folders. Their file names are encrypted, and
  their files are on disk only while unlocked.
- **Version history and trash.** Earlier versions and deleted files are kept
  for 30 days.
- **zstd compression** before encryption, for files that shrink.
- **Encrypted cloud backup** to Backblaze B2 or any S3 storage, daily or
  continuous. You can restore single files, folders, vaults or the whole
  server from the admin UI.
- **Admin UI** with live charts, plus users, quotas, devices, transfers,
  storage volumes and one-line client install commands.
- **Self-updating clients**, conflict copies, ignore rules (`.gocdignore`),
  speed limits and resumable uploads.

## Quick start

You need Linux with podman and podman-compose, plus a MySQL or MariaDB
database.

```sh
git clone https://github.com/willie-engelbrecht/go-clouddrive.git
cd go-clouddrive
cp .env.example .env        # database, admin account, PUBLIC_URL=https://<this host>:8443

sudo mkdir -p /opt/go-clouddrive/data
sudo chown 65532:65532 /opt/go-clouddrive/data   # rootless: see the guide

podman-compose up -d --build
```

The first build takes several minutes because it also builds the client
installers (.exe for Windows, .rpm and .deb). Then:

1. Open `https://<host>:8443/admin/` and sign in with `ADMIN_USER` /
   `ADMIN_PASSWORD` from `.env`.
2. Create a user, then a sign-in token for that user.
3. On a computer, run the command from the **Install clients** page. Sign in
   with the server URL, the username and the token, then choose a passphrase.

To update:

```sh
git pull && podman-compose build && podman-compose down && podman-compose up -d
# server-only change? skip rebuilding the clients:
git pull && GOCD_CLIENTS=keep podman-compose build && podman-compose down && podman-compose up -d
```

## Screenshots

| Desktop: performance | Desktop: settings |
|:-:|:-:|
| <img src="docs/screenshots/desktop-performance.png" width="420" alt="Performance window"> | <img src="docs/screenshots/desktop-settings.png" width="420" alt="Settings window"> |

| Android: files | Android: shared and vaults | Android: actions |
|:-:|:-:|:-:|
| <img src="docs/screenshots/android-photos.png" width="220" alt="Files grid with previews"> | <img src="docs/screenshots/android-shared.png" width="220" alt="Shared folders and vaults"> | <img src="docs/screenshots/android-actions.png" width="220" alt="File actions"> |

More screenshots are in the [full guide](docs/GUIDE.md).

## Documentation

- **[The full guide](docs/GUIDE.md)** covers configuration, backups and restore,
  every client feature, the command line, encryption details and building
  from source.
- [mobile/README.md](mobile/README.md): building the Android app.
- [TESTING.md](TESTING.md): the tests and manual test plans.

## Development

```sh
go vet ./...
GOCD_TEST_ENV=path/to/test.env go test ./... -count=1   # server tests need MySQL
```

## License

[Apache License 2.0](LICENSE.txt)
