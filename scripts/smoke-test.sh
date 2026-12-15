#!/bin/sh
# Checks that a freshly started stack actually works. Run it right after
#   docker compose up --build -d
# Exits non-zero on the first failed check, so CI can use it too.
set -eu

CATALOG="${CATALOG:-http://localhost:8080}"
REVIEWS="${REVIEWS:-http://localhost:8090}"
PROMETHEUS="${PROMETHEUS:-http://localhost:9090}"
GRAFANA="${GRAFANA:-http://localhost:3000}"

pass() { printf '  ok   %s\n' "$1"; }
fail() { printf '  FAIL %s\n' "$1"; exit 1; }

check_contains() { # url, needle, description
  curl -fsS "$1" | grep -q "$2" && pass "$3" || fail "$3"
}

printf 'Checking the applications through their sidecars\n'
check_contains "$CATALOG/products" 'p-1001' "catalog answers /products"
check_contains "$CATALOG/products/p-1001" 'Mechanical Keyboard' "catalog answers /products/{id}"
check_contains "$REVIEWS/reviews/p-1001" 'stars' "reviews answers /reviews/{id}"

printf 'Checking the sidecars themselves\n'
check_contains "$CATALOG/sidecar/health" '"service":"catalog"' "catalog sidecar is healthy"
check_contains "$REVIEWS/sidecar/health" '"service":"reviews"' "reviews sidecar is healthy"
check_contains "$CATALOG/metrics" 'sidecar_requests_total' "catalog sidecar exposes metrics"
check_contains "$REVIEWS/metrics" 'sidecar_requests_total' "reviews sidecar exposes metrics"

printf 'Checking that responses are marked by the sidecar\n'
curl -fsS -o /dev/null -D /tmp/smoke-headers.txt "$CATALOG/products/p-1002"
grep -qi '^x-sidecar: *catalog' /tmp/smoke-headers.txt && pass "X-Sidecar header present" || fail "X-Sidecar header present"
grep -qi '^x-request-id:' /tmp/smoke-headers.txt && pass "X-Request-Id header present" || fail "X-Request-Id header present"

curl -fsS -o /dev/null -D /tmp/smoke-headers2.txt "$CATALOG/products/p-1002"
grep -qi '^x-cache: *HIT' /tmp/smoke-headers2.txt && pass "second request is a cache HIT" || fail "second request is a cache HIT"

printf 'Checking the observability stack\n'
curl -fsS -o /dev/null "$PROMETHEUS/-/healthy" && pass "Prometheus is up" || fail "Prometheus is up"
curl -fsS "$PROMETHEUS/api/v1/targets?state=active" | grep -q '"health":"up"' \
  && pass "Prometheus has healthy targets" || fail "Prometheus has healthy targets"
curl -fsS -o /dev/null "$GRAFANA/api/health" && pass "Grafana is up" || fail "Grafana is up"

printf '\nAll checks passed.\n'
