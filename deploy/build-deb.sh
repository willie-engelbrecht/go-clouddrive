#!/usr/bin/env bash
# Build the Debian / Ubuntu package of the client the server offers for download:
#   go-clouddrive-VERSION_amd64.deb
# VERSION is dd-mm-yy.nn: GOCD_VERSION if set (the container build sets it),
# otherwise the next build number of today from deploy/version.sh.
#
# The program needs at least the glibc it was built with, so this runs on the
# oldest release the package supports: the container build uses Ubuntu 22.04,
# for Ubuntu 22.04+ and Debian 12+. Needs Go and:
#   apt-get install gcc libc6-dev pkg-config dpkg-dev libgl1-mesa-dev libx11-dev libxcursor-dev \
#     libxrandr-dev libxinerama-dev libxi-dev libxxf86vm-dev libxkbcommon-dev libwayland-dev
#
# Usage (from the repository root): deploy/build-deb.sh [OUT_DIR]   default: dist/clients
set -euo pipefail

OUT=${1:-dist/clients}
VERSION=${GOCD_VERSION:-$(sh deploy/version.sh dist/.buildno)}
# apt needs a version that sorts by date: dd-mm-yy.nn becomes yy.mm.dd.nn.
IFS=-. read -r dd mm yy nn <<<"$VERSION"
DEB_VERSION=$yy.$mm.$dd.$nn
LDFLAGS="-s -w -X go-clouddrive/internal/shared/version.Version=$VERSION"
mkdir -p "$OUT"
rm -f "$OUT"/go-clouddrive-*_amd64.deb
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
pkg=$work/pkg

echo "==> Linux client $VERSION"
CGO_ENABLED=1 go build -trimpath -ldflags "$LDFLAGS" -o "$pkg/usr/bin/gocd" ./cmd/client
install -Dm644 assets/icon.png "$pkg/usr/share/icons/hicolor/512x512/apps/go-clouddrive.png"
install -Dm644 deploy/go-clouddrive.desktop "$pkg/usr/share/applications/go-clouddrive.desktop"

echo "==> .deb"
# Depends: the packages of the shared libraries the program links, and of
# those the window toolkit (GLFW) only opens when it starts.
mkdir -p "$work/debian" "$pkg/DEBIAN"
touch "$work/debian/control"
deps=$(cd "$work" && dpkg-shlibdeps -O pkg/usr/bin/gocd | sed -n 's/^shlibs:Depends=//p')
deps="$deps, libx11-6, libx11-xcb1, libxcursor1, libxrandr2, libxinerama1, libxi6, libxext6, libxkbcommon0"
cat >"$pkg/DEBIAN/control" <<EOF
Package: go-clouddrive
Version: $DEB_VERSION
Architecture: amd64
Maintainer: Go-CloudDrive <noreply@localhost>
Installed-Size: $(du -sk "$pkg/usr" | cut -f1)
Depends: $deps
Section: net
Priority: optional
Description: Go-CloudDrive file sync client
 Keeps a local folder in sync with a Go-CloudDrive server. Files are encrypted
 on this computer before they are uploaded.
EOF
dpkg-deb --root-owner-group --build "$pkg" "$OUT/go-clouddrive-${VERSION}_amd64.deb"
ls -l "$OUT"
