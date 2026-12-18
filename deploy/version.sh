#!/bin/sh
# Prints the next build version, dd-mm-yy.nn: the UTC date and the number of
# this build on that day. The day's count is kept in STATE_DIR/buildno.
# Usage: deploy/version.sh STATE_DIR
set -eu
dir=${1:?usage: version.sh STATE_DIR}
mkdir -p "$dir"
today=$(date -u +%d-%m-%y)
n=0
if [ -f "$dir/buildno" ]; then
  read -r day last < "$dir/buildno" || true
  if [ "${day:-}" = "$today" ]; then n=${last:-0}; fi
fi
n=$((n + 1))
echo "$today $n" > "$dir/buildno"
printf '%s.%02d\n' "$today" "$n"
