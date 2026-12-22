#!/bin/sh
# Builds the release APK with a version like the desktop client's, dd-mm-yy.nn:
# the UTC date and the number of this build on that day (deploy/version.sh,
# counted in dist/.buildno-android). Android also needs a version code that
# only grows: yymmddnn. Set GOCD_VERSION to build a given version.
set -eu
cd "$(dirname "$0")"
VERSION=${GOCD_VERSION:-$(sh ../deploy/version.sh ../dist/.buildno-android)}
CODE=$(echo "$VERSION" | sed -E 's/^([0-9]{2})-([0-9]{2})-([0-9]{2})\.([0-9]{2})$/\3\2\1\4/')
case "$CODE" in
  "" | *[!0-9]*) echo "version must look like dd-mm-yy.nn, not $VERSION" >&2; exit 1 ;;
esac
flutter build apk --release --build-name="$VERSION" --build-number="$CODE"
echo "Cloud Drive $VERSION: mobile/build/app/outputs/flutter-apk/app-release.apk"
