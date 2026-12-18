#!/usr/bin/env bash
# Build and (re)start the Go-CloudDrive server container with podman.
#
# Usage (from the repository root, inside Linux / WSL):
#   deploy/run-dev.sh [ENV_FILE]          default ENV_FILE: ./.env
#
# Environment overrides:
#   DATA_DIR   host directory mounted at /data   (default: ~/gocd-data)
#   CONTAINER  container name                    (default: gocd-server)
#   NO_TLS=1   serve plain HTTP instead of a generated self-signed certificate
set -euo pipefail

ENV_FILE=${1:-.env}
DATA_DIR=${DATA_DIR:-$HOME/gocd-data}
CONTAINER=${CONTAINER:-gocd-server}
IMAGE=localhost/gocd-server:latest

[ -f "$ENV_FILE" ] || { echo "env file $ENV_FILE not found (see .env.example)"; exit 1; }

echo "==> building $IMAGE"
podman build --format docker -f deploy/Containerfile -t "$IMAGE" .

mkdir -p "$DATA_DIR/vol1" "$DATA_DIR/tls"

tls_args=()
if [ "${NO_TLS:-}" != "1" ]; then
  if [ ! -f "$DATA_DIR/tls/server.crt" ]; then
    echo "==> generating self-signed certificate"
    ips=$( (ip -4 -o addr show scope global 2>/dev/null || true) | awk '{split($4,a,"/"); print "IP:" a[1]}' | paste -sd, -)
    san="DNS:localhost,DNS:$(uname -n),IP:127.0.0.1${ips:+,$ips}"
    openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 825 \
      -subj "/CN=Go-CloudDrive" -addext "subjectAltName=$san" \
      -keyout "$DATA_DIR/tls/server.key" -out "$DATA_DIR/tls/server.crt" 2>/dev/null
    echo "    SAN: $san"
  fi
  tls_args=(-e TLS_CERT=/data/tls/server.crt -e TLS_KEY=/data/tls/server.key)
fi

# The image runs as uid 65532 (distroless "nonroot"); give it the data dir
# inside the rootless user namespace.
podman unshare chown -R 65532:65532 "$DATA_DIR"

podman rm -f "$CONTAINER" >/dev/null 2>&1 || true
echo "==> starting $CONTAINER (data: $DATA_DIR -> /data)"
podman run -d --name "$CONTAINER" \
  --network=host \
  --env-file "$ENV_FILE" \
  -e DEFAULT_VOLUME_PATH=/data/vol1 \
  "${tls_args[@]}" \
  -v "$DATA_DIR:/data:Z" \
  --restart=unless-stopped \
  "$IMAGE"

echo "==> waiting for health"
for _ in $(seq 1 60); do
  if podman exec "$CONTAINER" /usr/local/bin/gocd-server -healthcheck -env "" >/dev/null 2>&1; then
    echo "    healthy"
    podman ps --filter "name=$CONTAINER" --format "{{.Names}}  {{.Status}}"
    exit 0
  fi
  sleep 2
done
echo "server did not become healthy; logs:"
podman logs --tail 50 "$CONTAINER"
exit 1
