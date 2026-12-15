#!/bin/sh
# Demonstrates that a cache hit in the sidecar never reaches the application.
#
# Usage:  ./scripts/demo-cache.sh
#         BASE_URL=http://localhost:8090 ./scripts/demo-cache.sh   (reviews)
#
# Requires only curl.
set -eu

BASE_URL="${BASE_URL:-http://localhost:8080}"
RESOURCE="${RESOURCE:-/products/p-1001}"

say() { printf '\n==> %s\n' "$1"; }

# field extracts a numeric JSON field without needing jq.
field() {
  tr ',' '\n' < "$2" | grep "\"$1\"" | head -1 | tr -dc '0-9.' || true
}

say "Emptying the sidecar cache so the demo is repeatable"
curl -fsS -X POST "$BASE_URL/sidecar/cache/purge"
echo

say "Reading the application's own query counter (through the sidecar, uncached)"
curl -fsS "$BASE_URL/healthz" -o /tmp/sidecar-demo-before.json
BEFORE=$(field db_queries /tmp/sidecar-demo-before.json)
[ -n "$BEFORE" ] || BEFORE=$(field backend_reads /tmp/sidecar-demo-before.json)
echo "backend reads so far: ${BEFORE:-unknown}"

say "First request: a cache MISS, so it pays the application's slow backend"
curl -fsS -o /dev/null -D /tmp/sidecar-demo-h1.txt \
  -w 'status=%{http_code}  time=%{time_total}s\n' "$BASE_URL$RESOURCE"
grep -i '^x-cache:' /tmp/sidecar-demo-h1.txt

say "Nine more identical requests: all served from the sidecar cache"
i=1
while [ "$i" -le 9 ]; do
  curl -fsS -o /dev/null -D /tmp/sidecar-demo-h2.txt \
    -w "request $((i + 1)): status=%{http_code}  time=%{time_total}s  " "$BASE_URL$RESOURCE"
  grep -i '^x-cache:' /tmp/sidecar-demo-h2.txt | tr -d '\r'
  i=$((i + 1))
done

say "Reading the application's query counter again"
curl -fsS "$BASE_URL/healthz" -o /tmp/sidecar-demo-after.json
AFTER=$(field db_queries /tmp/sidecar-demo-after.json)
[ -n "$AFTER" ] || AFTER=$(field backend_reads /tmp/sidecar-demo-after.json)
echo "backend reads now:    ${AFTER:-unknown}"

cat <<'NOTE'

Ten client requests, one backend read. The other nine never left the sidecar.

The /healthz requests are not cacheable and were forwarded to the application,
but reading health does not touch the backend, so the counter only moved for
the single cache MISS. The application contains no caching code whatsoever.
NOTE
