#!/bin/sh
# Demonstrates the three resilience behaviours of the sidecar, in order:
#   Act 1  retries with backoff, then the circuit breaker opening
#   Act 2  automatic recovery: open -> half-open -> closed
#   Act 3  stale-on-error: an expired cache entry beats an error page
#
# Usage:  ./scripts/demo-failure.sh
# Requires only curl.
set -eu

BASE_URL="${BASE_URL:-http://localhost:8080}"
RESOURCE="${RESOURCE:-/products/p-1001}"
CACHE_TTL_SECONDS="${CACHE_TTL_SECONDS:-15}"
COOLDOWN_SECONDS="${COOLDOWN_SECONDS:-10}"

say()     { printf '\n==> %s\n' "$1"; }
breaker() { curl -fsS "$BASE_URL/sidecar/health" | tr ',' '\n' | grep breaker_state | cut -d'"' -f4; }
fail_rate() { curl -fsS -X POST "$BASE_URL/admin/fail?rate=$1" > /dev/null; }

# request prints status, duration, and the sidecar's own headers.
# Takes an optional path; defaults to $RESOURCE.
request() {
  curl -sS -o /dev/null -D /tmp/sidecar-fail-h.txt \
    -w "  status=%{http_code}  time=%{time_total}s" "$BASE_URL${1:-$RESOURCE}" || true
  grep -iE '^x-(cache|upstream-attempts):' /tmp/sidecar-fail-h.txt \
    | tr -d '\r' | tr '\n' ' ' | sed 's/^/  /'
  echo
}

printf '################ Act 1: retries and the circuit breaker ################\n'

say "Starting from an empty cache, so every request must reach the application"
curl -fsS -X POST "$BASE_URL/sidecar/cache/purge" > /dev/null
echo "breaker: $(breaker)"

say "Breaking the application: every backend read now fails"
fail_rate 1

say "Sending 10 requests at a broken application"
i=1
while [ "$i" -le 10 ]; do
  printf 'request %2d:' "$i"
  request
  i=$((i + 1))
done

say "Breaker state"
echo "breaker: $(breaker)"
cat <<'NOTE'

  - each early request was retried with exponential backoff and jitter
    (X-Upstream-Attempts shows how many tries it took)
  - after RETRY and failure thresholds were crossed the breaker opened
  - from then on requests return 503 instantly, in microseconds, without
    touching the application at all: it is left alone to recover
NOTE

printf '\n################ Act 2: automatic recovery ################\n'

say "Repairing the application"
fail_rate 0

say "Waiting out the breaker cooldown (${COOLDOWN_SECONDS}s)"
sleep "$((COOLDOWN_SECONDS + 1))"

say "Probing: the breaker allows a limited number of probe requests"
# Three DIFFERENT resources, so every probe really reaches the application.
# Asking for the same one three times would be answered from the cache and the
# breaker would never see enough successes to close.
for path in /products/p-1001 /products/p-1002 /products/p-1003; do
  printf '%-22s' "GET $path"
  request "$path"
done
echo "breaker: $(breaker)"
echo
echo "  The breaker closed itself after the probes succeeded. No restart needed."

printf '\n################ Act 3: stale-on-error ################\n'

say "Warming the cache with one good response"
curl -fsS -X POST "$BASE_URL/sidecar/cache/purge" > /dev/null
printf 'warm-up:   '
request

say "Breaking the application again"
fail_rate 1

say "Waiting for the cache entry to expire (${CACHE_TTL_SECONDS}s TTL)"
sleep "$((CACHE_TTL_SECONDS + 2))"

say "Requesting the expired resource while the application is down"
printf 'request:   '
request

cat <<'NOTE'

  X-Cache: STALE and status 200. The entry was past its TTL, the application
  could not refresh it, so the sidecar served the last known good copy rather
  than an error. Expired entries are kept for exactly this reason: the cache is
  a resilience feature, not only a speed-up.
NOTE

say "Repairing the application before leaving"
fail_rate 0

# The breaker may still be open from the traffic that was failing a moment ago,
# especially when the loadgen container is running alongside this demo. Wait for
# it to close on its own rather than ending the demo on a scary-looking "open":
# the cooldown has to elapse and then a probe has to succeed.
waited=0
while [ "$waited" -lt 40 ]; do
  [ "$(breaker)" = "closed" ] && break
  sleep 2
  waited=$((waited + 2))
  curl -sS -o /dev/null "$BASE_URL$RESOURCE" || true   # supply a probe
done

if [ "$(breaker)" = "closed" ]; then
  echo "breaker: closed (recovered on its own after ${waited}s)"
else
  echo "breaker: $(breaker) - still recovering; give it a few more seconds"
fi
