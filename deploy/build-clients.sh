#!/usr/bin/env bash
# Build the client installers the server offers for download:
#   gocd.exe                  Windows client (cross-compiled with MinGW)
#   go-clouddrive.x86_64.rpm  Fedora / RHEL package
#
# Runs on Fedora (deploy/Containerfile uses it). Needs:
#   dnf install golang gcc mingw64-gcc rpm-build libX11-devel libXcursor-devel libXrandr-devel \
#     libXinerama-devel libXi-devel libXxf86vm-devel mesa-libGL-devel libxkbcommon-devel wayland-devel
#
# Usage (from the repository root): deploy/build-clients.sh [OUT_DIR]   default: dist/clients
set -euo pipefail

OUT=${1:-dist/clients}
VERSION=0.1.0
RELEASE=$(date -u +%Y%m%d%H%M)   # every build is an upgrade for dnf
mkdir -p "$OUT"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

echo "==> Windows client"
CGO_ENABLED=1 GOOS=windows GOARCH=amd64 CC=x86_64-w64-mingw32-gcc \
  go build -trimpath -ldflags "-s -w -H windowsgui" -o "$OUT/gocd.exe" ./cmd/client

echo "==> Linux client"
CGO_ENABLED=1 go build -trimpath -ldflags "-s -w" -o "$work/gocd" ./cmd/client

echo "==> RPM"
mkdir -p "$work/rpm/SOURCES"
cp "$work/gocd" assets/icon.png deploy/go-clouddrive.desktop "$work/rpm/SOURCES/"
rpmbuild -bb --quiet --define "_topdir $work/rpm" \
  --define "gocd_version $VERSION" --define "gocd_release $RELEASE" deploy/go-clouddrive.spec
cp "$work"/rpm/RPMS/x86_64/go-clouddrive-*.rpm "$OUT/go-clouddrive.x86_64.rpm"
ls -l "$OUT"
