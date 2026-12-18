#!/usr/bin/env bash
# Build the client installers the server offers for download:
#   go-clouddrive-VERSION.exe         Windows client (cross-compiled with MinGW)
#   go-clouddrive-VERSION.x86_64.rpm  Fedora / RHEL package
# VERSION is dd-mm-yy.nn: GOCD_VERSION if set (the container build sets it),
# otherwise the next build number of today from deploy/version.sh.
#
# Runs on Fedora (deploy/Containerfile uses it). Needs:
#   dnf install golang gcc mingw64-gcc rpm-build libX11-devel libXcursor-devel libXrandr-devel \
#     libXinerama-devel libXi-devel libXxf86vm-devel mesa-libGL-devel libxkbcommon-devel wayland-devel
#
# Usage (from the repository root): deploy/build-clients.sh [OUT_DIR]   default: dist/clients
set -euo pipefail

OUT=${1:-dist/clients}
VERSION=${GOCD_VERSION:-$(sh deploy/version.sh dist/.buildno)}
# dnf needs a version that sorts by date: dd-mm-yy.nn becomes yy.mm.dd.nn.
IFS=-. read -r dd mm yy nn <<<"$VERSION"
RPM_VERSION=$yy.$mm.$dd.$nn
LDFLAGS="-s -w -X go-clouddrive/internal/shared/version.Version=$VERSION"
mkdir -p "$OUT"
rm -f "$OUT"/go-clouddrive-*.exe "$OUT"/go-clouddrive-*.x86_64.rpm "$OUT"/gocd.exe "$OUT"/go-clouddrive.x86_64.rpm
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

echo "==> Windows client $VERSION"
CGO_ENABLED=1 GOOS=windows GOARCH=amd64 CC=x86_64-w64-mingw32-gcc \
  go build -trimpath -ldflags "$LDFLAGS -H windowsgui" -o "$OUT/go-clouddrive-$VERSION.exe" ./cmd/client

echo "==> Linux client"
CGO_ENABLED=1 go build -trimpath -ldflags "$LDFLAGS" -o "$work/gocd" ./cmd/client

echo "==> RPM"
mkdir -p "$work/rpm/SOURCES"
cp "$work/gocd" assets/icon.png deploy/go-clouddrive.desktop "$work/rpm/SOURCES/"
rpmbuild -bb --quiet --define "_topdir $work/rpm" \
  --define "gocd_version $RPM_VERSION" --define "gocd_release 1" deploy/go-clouddrive.spec
cp "$work"/rpm/RPMS/x86_64/go-clouddrive-*.rpm "$OUT/go-clouddrive-$VERSION.x86_64.rpm"
ls -l "$OUT"
