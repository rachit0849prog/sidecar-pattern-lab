#!/bin/sh
# Runs catalog + its sidecar WITHOUT Docker, for anyone who wants to poke at
# the code directly. Needs the Go toolchain. Compose is the supported path;
# this is a convenience for development.
set -eu

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
TMP="$(mktemp -d)"
trap 'kill 0 2>/dev/null || true; rm -rf "$TMP"' EXIT INT TERM

echo "Building..."
(cd "$ROOT/services/catalog" && go build -o "$TMP/catalog" .)
(cd "$ROOT/services/sidecar" && go build -o "$TMP/sidecar" .)

CATALOG_ADDR=127.0.0.1:18081 "$TMP/catalog" &

SERVICE_NAME=catalog \
LISTEN_ADDR=127.0.0.1:18080 \
UPSTREAM_URL=http://127.0.0.1:18081 \
CACHE_PATH_PREFIXES=/products \
CACHE_TTL=15s \
  "$TMP/sidecar" &

sleep 1
cat <<'NOTE'

Running. Try:
  curl -i http://localhost:18080/products/p-1001      # MISS, slow
  curl -i http://localhost:18080/products/p-1001      # HIT, fast
  curl    http://localhost:18080/metrics
  BASE_URL=http://localhost:18080 ./scripts/demo-cache.sh

Press Ctrl-C to stop.
NOTE
wait
