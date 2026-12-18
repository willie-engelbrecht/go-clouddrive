#!/bin/sh
# Container entrypoint (Dockerfile): on first start, creates a self-signed TLS
# certificate at TLS_CERT/TLS_KEY unless files are already there (put your own
# certificate there to use it), then runs the server.
# The certificate names localhost, the host in PUBLIC_URL and any extra names
# or addresses in TLS_HOSTS (comma-separated).
set -eu

if [ -n "${TLS_CERT:-}" ] && [ ! -f "$TLS_CERT" ]; then
  mkdir -p "$(dirname "$TLS_CERT")" "$(dirname "$TLS_KEY")"
  san="DNS:localhost,IP:127.0.0.1"
  host=$(printf '%s' "${PUBLIC_URL:-}" | sed -E 's#^[a-zA-Z]+://##; s#^\[([^]]*)\].*#\1#; s#[:/].*$##')
  for h in $host $(printf '%s' "${TLS_HOSTS:-}" | tr ',' ' '); do
    case $h in
      *:*) san="$san,IP:$h" ;;          # IPv6
      *[!0-9.]*) san="$san,DNS:$h" ;;   # name
      *) san="$san,IP:$h" ;;            # IPv4
    esac
  done
  openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 825 \
    -subj "/CN=Go-CloudDrive" -addext "subjectAltName=$san" \
    -keyout "$TLS_KEY" -out "$TLS_CERT" 2>/dev/null
  chmod 600 "$TLS_KEY"
  echo "generated self-signed certificate $TLS_CERT ($san)"
fi

exec /usr/local/bin/gocd-server -env "" "$@"
