# Sidecar pattern lab

**PVL topic 27 — "Sidecar for caching / logging / metrics: implement a sidecar pattern to enhance service functionality without touching core logic."**

PVL for Modern Distributed Systems, HFT Stuttgart, winter semester 2026/27.

> **Team:** Rachit Mittal

Two ordinary HTTP applications that contain no caching, no metrics, no retries,
no correlation ids and no structured logging. Every one of those capabilities is
added from the outside by a **sidecar proxy** that runs in its own container and
shares the application's network namespace.

The applications never learn that any of it happened.

```
docker compose up --build        # the whole system, one command
```

---

## 1. What this demonstrates, and why

Cross-cutting concerns — observability, caching, resilience, correlation — are
the same in every service, yet they are usually copy-pasted into every codebase
in a slightly different way. The sidecar pattern moves them out of the
application entirely and into a process deployed beside it. It is the idea
behind Envoy in Istio, behind Dapr, and behind every logging agent that has ever
been bolted onto a pod.

This lab makes that claim falsifiable rather than decorative:

| Claim | How you can check it |
| --- | --- |
| The applications have no cross-cutting code | `services/catalog/main.go` and `services/reviews/main.go` — no metrics, no cache, no retry, no request ids |
| The sidecar adds caching | `./scripts/demo-cache.sh` → 10 client requests, **1** backend read |
| The sidecar adds observability | `curl localhost:8080/metrics`, then the Grafana dashboard |
| The sidecar adds resilience | `./scripts/demo-failure.sh` → retries, breaker opens, recovers, serves stale |
| One sidecar fits many applications | the **same image** runs in front of catalog and reviews, configured only by environment variables |
| Nothing can bypass the sidecar | the application port is never published; the sidecar owns the only published port |

The last row is what makes this a sidecar and not just a proxy sitting somewhere
in the network. See section 4.

**Why this topic.** It is a pattern with a visible before/after: you can read the
application code, see that it does nothing special, and then watch latency drop
by three orders of magnitude and a full Prometheus dashboard appear without a
single line of application change.

---

## 2. Architecture

![Architecture](docs/architecture.svg)

```
                   ┌──────── shared network namespace (service: catalog) ───────┐
                   │                                                            │
 client ──:8080──▶ │  sidecar  0.0.0.0:8080  ──▶  catalog  127.0.0.1:8081       │ ◀── Prometheus
                   │  cache · metrics · logs      slow "database"                │     scrapes /metrics
                   │  retry · circuit breaker     no cross-cutting code          │
                   └────────────────────────────────────────────────────────────┘

                   ┌──────── shared network namespace (service: reviews) ───────┐
                   │                                                            │
 client ──:8090──▶ │  sidecar  0.0.0.0:8080  ──▶  reviews  127.0.0.1:8081       │ ◀── Prometheus
                   │  same image, shorter TTL,    no cross-cutting code          │
                   │  stricter breaker                                           │
                   └────────────────────────────────────────────────────────────┘

 Grafana :3000 ──▶ Prometheus :9090
```

### Services

| Container | Role | Language | Listens on |
| --- | --- | --- | --- |
| `catalog` | Core business service: product catalog with a deliberately slow backend | Go (stdlib only) | `127.0.0.1:8081` — **not published** |
| `catalog-sidecar` | Sidecar for `catalog` | Go (stdlib only) | `0.0.0.0:8080` in catalog's namespace |
| `reviews` | Second core service: product reviews. Proves the sidecar is generic | Go (stdlib only) | `127.0.0.1:8081` — **not published** |
| `reviews-sidecar` | Sidecar for `reviews`, same image, different configuration | Go (stdlib only) | `0.0.0.0:8080` in reviews' namespace |
| `prometheus` | Scrapes both sidecars | `prom/prometheus:v3.1.0` | `9090` |
| `grafana` | Provisioned dashboard, anonymous viewer access | `grafana/grafana:11.5.2` | `3000` |
| `loadgen` | Demo aid: a steady trickle of traffic so the dashboard is not empty | Go (stdlib only) | — |

### Ports that must be open

| Port | Reaches | Notes |
| --- | --- | --- |
| **8080** | catalog, **via its sidecar** | the application itself is unreachable from outside |
| **8090** | reviews, **via its sidecar** | same |
| **9090** | Prometheus | target list at `/targets` |
| **3000** | Grafana | no login required |

The applications' own port `8081` is bound to loopback inside the shared
namespace and is published nowhere. That is intentional and load-bearing for the
demonstration.

---

## 3. Build, run and test

### What you need

* **Docker Desktop**, installed and running. Everything else — Go, Prometheus,
  Grafana — is supplied by the containers, so no local toolchain is required.
* **Git**, only if you are cloning the repository rather than working from a
  copy you already have.
* Roughly 1 GB of disk for the images, and ports 8080, 8090, 9090 and 3000 free.

Check that Docker and Compose are available:

```bash
docker --version
docker compose version
```

If `docker --version` works but the next command reports that the daemon is
unreachable, Docker Desktop is installed but not started — open it and wait for
the whale icon to settle before continuing.

### Get the project

If you have not already opened the project:

```bash
git clone https://github.com/rachit0849prog/sidecar-pattern-lab.git
cd sidecar-pattern-lab
```

Run every command below from the project root — the directory containing
`compose.yaml`.

### Run everything

```bash
docker compose up --build
```

Compose waits for each application's healthcheck before starting its sidecar, so
when the command settles, the system is ready. The first build takes a minute or
two; afterwards it is cached.

![docker compose ps](docs/screenshots/01-compose-ps.png)

All four application containers report `healthy`. Note the **PORTS column**:
`catalog` publishes `8080` and `reviews` publishes `8090`, but both sidecars
have nothing there at all. The sidecars own no ports of their own — they live
inside their application's network namespace, and the published port belongs to
that shared namespace.

### Verify it works

```bash
./scripts/smoke-test.sh
```

Checks both applications through their sidecars, both `/metrics` endpoints, the
sidecar response headers, a cache hit, Prometheus target health and Grafana.
It exits non-zero on the first failure, so CI can use it unchanged.

![Smoke test](docs/screenshots/02-smoke-test.png)

All 13 checks pass, including Prometheus target health and Grafana.

### Try it by hand

```bash
curl -i localhost:8080/products/p-1001     # X-Cache: MISS  — slow
curl -i localhost:8080/products/p-1001     # X-Cache: HIT   — instant
curl -i localhost:8090/reviews/p-1001      # the other service, same sidecar image
curl    localhost:8080/metrics             # Prometheus exposition, written by hand
curl    localhost:8080/sidecar/health      # breaker state, cache size
```

### Unit and integration tests

```bash
cd services/sidecar && go test -race ./...
```

34 tests covering the cache (keys, TTL, stale retention, eviction, request
collapsing), the circuit breaker (all state transitions, probe limits), the
Prometheus exposition format (cumulative buckets, label escaping, cardinality),
and the proxy end to end (cache hits, retries, non-retry of POST,
stale-on-error, breaker short-circuiting and recovery, correlation ids).

### Stop

```bash
docker compose down -v
```

---

## 4. How the sidecar is wired, and why it matters

In Compose the sidecar joins its application's network namespace:

```yaml
catalog:
  ports: ["8080:8080"]          # this port belongs to the shared namespace

catalog-sidecar:
  network_mode: "service:catalog"   # same localhost, same published ports
```

Consequences, all of them deliberate:

* the sidecar reaches the application over `127.0.0.1` — no service discovery,
  no network hop, no TLS needed between them
* the application binds loopback only, so **no client can reach it directly**
* the published port `8080` belongs to the shared namespace, and the sidecar is
  what listens there
* Prometheus scraping `catalog:8080/metrics` is answered by the sidecar, even
  though the DNS name belongs to the application container

This is exactly how a sidecar container behaves inside a Kubernetes pod. The
Compose equivalent is `network_mode: "service:<name>"`.

---

## 5. Demonstration

### 5.1 Caching — the application is read once for ten requests

```bash
./scripts/demo-cache.sh
```

Real output from this repository:

```
==> Reading the application's own query counter (through the sidecar, uncached)
backend reads so far: 82

==> First request: a cache MISS, so it pays the application's slow backend
status=200  time=0.519073s
X-Cache: MISS

==> Nine more identical requests: all served from the sidecar cache
request 2: status=200  time=0.001753s  X-Cache: HIT
request 3: status=200  time=0.002360s  X-Cache: HIT
...
request 10: status=200  time=0.001095s  X-Cache: HIT

==> Reading the application's query counter again
backend reads now:    83
```

![Caching demo](docs/screenshots/03-cache-demo.png)

**519 ms → 1 ms**, and the application's own counter moved from 82 to 83 —
exactly one backend read for ten client requests. `docker compose logs catalog`
confirms it from the other side: one `served /products/p-1001` line, not ten.

Run this with the `loadgen` container stopped (`docker compose stop loadgen`),
otherwise its background traffic also increments the counter and the "+1" is
obscured.

### 5.2 Failure and recovery

```bash
./scripts/demo-failure.sh
```

Three acts, all real output:

**Act 1 — retries, then the breaker opens.** The application is told to fail
every backend read (`POST /admin/fail?rate=1`):

```
request  1:  status=500  time=1.655520s  X-Cache: MISS X-Upstream-Attempts: 3
request  2:  status=503  time=0.001522s  X-Cache: MISS
request  3:  status=503  time=0.001535s  X-Cache: MISS
...
request 10:  status=503  time=0.000945s  X-Cache: MISS
breaker: open
```

Request 1 was retried three times with exponential backoff and jitter, taking
1.65s before giving up. By request 2 the breaker had already opened: the
`loadgen` container was failing against the same broken application at the same
time, so the five-consecutive-failure threshold was crossed during request 1's
retries. From then on the sidecar answers in **under a millisecond without
touching the application at all** — a struggling service is given room to
recover instead of being hammered by every client's retries.

**Act 2 — recovery, with no restart.** The application is repaired, the cooldown
elapses, and the breaker lets a limited number of probes through:

```
GET /products/p-1001    status=200  time=0.460778s  X-Cache: MISS X-Upstream-Attempts: 1
GET /products/p-1002    status=200  time=0.562333s  X-Cache: MISS X-Upstream-Attempts: 1
GET /products/p-1003    status=200  time=0.001616s  X-Cache: HIT
breaker: closed
```

`closed → open → half-open → closed`, driven entirely by observed behaviour.

**Act 3 — stale-on-error.** A cache entry is warmed, the application is broken,
and the entry is allowed to expire:

```
==> Requesting the expired resource while the application is down
request:     status=200  time=0.002836s  X-Cache: STALE

==> Repairing the application before leaving
breaker: closed (recovered on its own after 8s)
```

![Failure demo](docs/screenshots/06-failure-demo-terminal.png)

The sidecar could not refresh the entry, so it served the last known good copy
rather than an error page. Expired entries are kept for exactly this reason: the
cache is a resilience feature, not only a speed-up.

The same story on the dashboard, caught mid-failure. `catalog` is **OPEN** in
red while `reviews` is still **CLOSED** in green — the breaker is per sidecar,
so one failing application never trips the other:

![Circuit breaker open](docs/screenshots/05-grafana-breaker-open.png)

Note the *Upstream health* panel: `server_error` and `retries` both climbing,
while *Responses by status code* keeps serving 200s from cache throughout.

### 5.2b Verified under live load

A real `docker compose up --build` run on an Apple Silicon Mac, with `loadgen`
driving ~4 req/s across five endpoints for about two and a half minutes:

```
loadgen: results so far: map[200 COLLAPSED:29 200 HIT:474 200 MISS:70]
```

| Measure | Value |
| --- | --- |
| Client requests served | **573** |
| Non-200 responses | **0** |
| Cache hits (never left the sidecar) | 474 (82.7%) |
| Collapsed into another in-flight request | 29 |
| Requests that actually reached an application | **70** (12.2%) |

The last row is confirmed twice over, from two independent sources: the sidecars
logged 70 cache misses, and the applications' own counters — which know nothing
about the sidecar — ended at 27 (`catalog`) + 43 (`reviews`) = **70**.

Request collapsing is visible in the logs too. Two clients asked for the same
resource at the same instant; one paid for the upstream call, the other waited
for it:

```json
{"path":"/reviews/p-1003","status":200,"duration_ms":256,"cache":"miss","upstream_attempts":1}
{"path":"/reviews/p-1003","status":200,"duration_ms":7,"cache":"collapsed","upstream_attempts":1}
```

### 5.3 Metrics and dashboards

Open **<http://localhost:3000/d/sidecar-pattern-lab>** — no login. The dashboard *Sidecar pattern lab*
is provisioned automatically and shows:

* cache hit ratio, and cache outcomes per second broken down by
  `hit / miss / stale / collapsed / bypass`
* p50 and p95 client-observed latency per route
* upstream outcomes, retry rate and short-circuited requests
* circuit breaker state per service, as `CLOSED` / `HALF-OPEN` / `OPEN`
* responses by status code

![Grafana dashboard](docs/screenshots/04-grafana-healthy.png)

Every series on it is produced by a sidecar. The applications expose nothing.
Note the latency panel: `/healthz` answers in 4.75 ms while `/products/{id}`
takes 472 ms — the uncached path pays the slow backend, the cached one does not.

Prometheus targets: **<http://localhost:9090/targets>**.

![Prometheus targets](docs/screenshots/07-prometheus-targets.png)

Both scrape targets are the *application* container names, yet it is the
sidecars that answer them — the clearest possible evidence of the shared
network namespace.

Run `./scripts/demo-failure.sh` with the dashboard open — the breaker stat turns
red, the retry line spikes, then everything settles back.

### 5.4 Structured logs and correlation ids

The applications log plain, unstructured lines. The sidecars emit JSON, one
object per request, with a correlation id that is generated if the client did
not supply one and propagated upstream as `X-Request-Id`:

```bash
docker compose logs catalog-sidecar | tail -3
```

```json
{"time":"...","level":"INFO","msg":"request","service":"catalog","component":"sidecar",
 "request_id":"a0fe5fd55d102da5","method":"GET","path":"/products/p-1001",
 "route":"/products/{id}","status":200,"duration_ms":0,"cache":"hit",
 "upstream_attempts":0,"breaker":"closed","bytes":82,"client_ip":"172.18.0.1"}
```

Supply your own id and it is honoured end to end:

```bash
curl -s -H 'X-Request-Id: trace-me' localhost:8080/products/p-1002 -o /dev/null -D - | grep -i request-id
```

---

## 6. What the sidecar provides

| Capability | Behaviour |
| --- | --- |
| **Response cache** | TTL per path prefix, safe methods only, key includes the sorted query string |
| **Request collapsing** | Concurrent misses for the same key become **one** upstream request, so a cold cache cannot stampede the application |
| **Stale-on-error** | Expired entries are retained and served when the application cannot refresh them |
| **Metrics** | Prometheus exposition on `/metrics`, hand-written, no client library |
| **Bounded cardinality** | `/products/p-1001` and `/products/p-1002` collapse to the route label `/products/{id}` |
| **Structured logging** | One JSON object per request on stdout |
| **Correlation ids** | `X-Request-Id` generated or honoured, propagated upstream, echoed to the client |
| **Retries** | Exponential backoff with full jitter, **only for idempotent methods** |
| **Circuit breaker** | Three states, automatic recovery through half-open probes |
| **Management-path exemption** | `/admin/*` is never gated by the breaker, so a broken application stays repairable |
| **Timeouts** | Per-attempt upstream deadline |
| **Graceful shutdown** | In-flight requests finish on `SIGTERM` |

### Response headers added by the sidecar

| Header | Meaning |
| --- | --- |
| `X-Cache` | `HIT`, `MISS`, `STALE`, `COLLAPSED` or `BYPASS` |
| `X-Cache-Age` | Age in seconds of a served cache entry |
| `X-Sidecar` | Which sidecar answered |
| `X-Request-Id` | Correlation id |
| `X-Upstream-Attempts` | How many tries the upstream call took |
| `Retry-After` | On a `503` from an open breaker |

### Configuration

One image, configured per instance. Defaults in brackets.

| Variable | Meaning |
| --- | --- |
| `SERVICE_NAME` | Label used in metrics and logs [`unknown`] |
| `LISTEN_ADDR` | Where the sidecar accepts client traffic [`0.0.0.0:8080`] |
| `UPSTREAM_URL` | The local application [`http://127.0.0.1:8081`] |
| `UPSTREAM_TIMEOUT` | Per-attempt deadline [`2s`] |
| `CACHE_ENABLED` | Master switch [`true`] |
| `CACHE_TTL` | Freshness window [`15s`] |
| `CACHE_PATH_PREFIXES` | Comma-separated cacheable prefixes [`/`] |
| `CACHE_MAX_ENTRIES` | Eviction bound [`1024`] |
| `SERVE_STALE_ON_ERROR` | Serve expired entries when upstream fails [`true`] |
| `RETRY_MAX_ATTEMPTS` | Attempts for idempotent requests [`3`] |
| `RETRY_BASE_BACKOFF` | First backoff step [`50ms`] |
| `BREAKER_ENABLED` | Master switch [`true`] |
| `BREAKER_FAILURE_THRESHOLD` | Consecutive failures before opening [`5`] |
| `BREAKER_COOLDOWN` | Time spent open [`10s`] |
| `BREAKER_HALF_OPEN_PROBES` | Successes needed to close [`2`] |
| `BREAKER_EXEMPT_PATH_PREFIXES` | Paths the breaker never blocks [`/admin`] |

The two instances differ on purpose: `catalog` caches `/products` for 15 s with a
tolerant breaker; `reviews` caches `/reviews` for 5 s with a stricter one. See
`compose.yaml`.

### Demo knobs on the applications

Both applications expose two endpoints that exist only to make the demos
reproducible. They are reached *through* the sidecar.

```bash
curl -X POST 'localhost:8080/admin/fail?rate=1'       # fail every backend read
curl -X POST 'localhost:8080/admin/fail?rate=0'       # healthy again
curl -X POST 'localhost:8080/admin/latency?ms=1200'   # make the backend slower
```

---

## 7. Repository layout

```
compose.yaml                     the whole system, one command
.env                             optional: overrides image registry and tag
services/
  catalog/     main.go           core service A — no cross-cutting code
  reviews/     main.go           core service B — no cross-cutting code
  sidecar/     main.go           server wiring, sidecar endpoints
               config.go         environment-driven configuration
               proxy.go          request flow: cache → breaker → retry → upstream
               cache.go          TTL cache, request collapsing, stale retention
               breaker.go        three-state circuit breaker
               metrics.go        Prometheus text exposition, hand-written
               *_test.go         34 tests, race-clean
  loadgen/     main.go           demo traffic
observability/
  prometheus/prometheus.yml      scrapes the sidecars, never the applications
  grafana/provisioning/          datasource + dashboard provider
  grafana/dashboards/            the provisioned dashboard
scripts/
  smoke-test.sh                  verifies a freshly started stack
  demo-cache.sh                  caching demonstration
  demo-failure.sh                failure, recovery and stale-on-error
  run-local.sh                   run without Docker, for development
docs/architecture.svg            the sketch above
docs/screenshots/                captures of a real run (see section 5)
```

Each service is its own Go module with **zero third-party dependencies**: every
feature here is built on the standard library. That keeps the images small, the
builds offline-friendly, and the mechanics legible — the Prometheus exposition
format, for instance, is about forty lines in `metrics.go` rather than an opaque
client library.

---

## 8. Images and registry

Images are pinned to exact versions; there is no `latest` anywhere. Base images
are `golang:1.24.7-alpine` for the build stage and `alpine:3.21` for the runtime
stage, and every container runs as an unprivileged user (uid 10001) with a
static binary and no toolchain in the final image.

`compose.yaml` carries `image:` next to `build:`, so the system also runs on a
machine that cannot build it:

```bash
REGISTRY=ghcr.io/<your-user> docker compose build
REGISTRY=ghcr.io/<your-user> docker compose push
REGISTRY=ghcr.io/<your-user> docker compose up      # pulls, does not build
```

`REGISTRY` and `TAG` default to `sidecar-pattern-lab` and `1.0.0`, so the stack
builds and runs with no configuration at all. The optional `.env` file only
exists to override them.

---

## 9. Design notes and limitations

Honest about what this is and is not:

* **The cache is per sidecar instance.** Two replicas of the same application
  would each keep their own. A shared cache (Redis) would change the trade-off
  from "no network hop, possible duplication" to "always consistent, always a
  hop". For a sidecar, local is the right default.
* **Eviction is oldest-first, not LRU.** A scan over a bounded map is honest and
  readable at this size; a real deployment would use an LRU list.
* **`Cache-Control` is respected only as `no-cache` on requests.** Full HTTP
  cache semantics (`Vary`, `ETag`, revalidation, `s-maxage`) are out of scope;
  TTL by path prefix is explicit and predictable for a lab.
* **POST is never retried.** Replaying a non-idempotent request could duplicate
  a side effect. Safety beats a slightly better success rate.
* **The breaker is per sidecar, not global.** This is correct for the pattern:
  each instance observes its own upstream.
* **The sidecar buffers responses** instead of streaming them, because it needs
  the whole body to cache it and to retry. That makes it unsuitable as-is for
  large downloads or streaming endpoints.
* **No TLS between sidecar and application.** They share a network namespace and
  talk over loopback, which never leaves the container.

### Possible extensions

Rate limiting per client, an outlier-detection policy across replicas,
OpenTelemetry tracing instead of bare correlation ids, and mTLS between
sidecars — which is the step that turns this into a service mesh.

---

## 10. AI assistance

This project was built with Claude (Anthropic). That is recorded here as well as
in the commit trailer, because a trailer is easy to miss.

**Written by Claude:** the service and sidecar code, the test suite, the
Dockerfiles, `compose.yaml`, the Prometheus and Grafana configuration, the demo
scripts, the architecture sketch and this README.

**Checked by Claude before hand-off**, in an environment with no Docker daemon,
which is why the code depends only on the Go standard library and could be run
directly:

* the 34 unit and integration tests, under `go test -race`
* a native run of both services behind their sidecars, exercising cache hits,
  retries, breaker open/close and stale-on-error via the scripts in `scripts/`
* the `/metrics` output parsed and checked against the Prometheus text format:
  unique series, `HELP`/`TYPE` present, cumulative buckets, `+Inf` equal to
  `_count`
* every PromQL query in the Grafana dashboard matched against a metric the
  sidecar actually exposes
* the pinned image tags confirmed to exist and to publish `arm64` builds

Three defects were found and fixed during those checks, which is the main reason
the checking is listed here rather than summarised as "tested":

1. With the breaker open, `POST /admin/fail?rate=0` was itself short-circuited,
   so a broken application could not be repaired through its own sidecar and the
   only way out was restarting the container. Fixed with
   `BREAKER_EXEMPT_PATH_PREFIXES`.
2. The breaker's recovery probes were being answered from the cache, so it never
   observed enough successes to close. The demo now probes distinct resources.
3. `${REGISTRY}` with no `.env` present expanded to an invalid image name.
   `compose.yaml` now carries its own defaults.

**Run and verified on my own machine:** `docker compose up --build` with the
full stack under Docker Desktop on Apple Silicon. The figures in section 5.2b
are from that run, and `network_mode: "service:<app>"` — the shared network
namespace the whole pattern rests on — was only ever exercised there.

---

## 11. Licence and third-party components

This project is released under the MIT Licence — see [LICENSE](LICENSE). The
MIT text is a standard legal form, identical in every project that uses it; the
copyright line is the only part specific to this repository.

**The code in this repository has no third-party dependencies.** Every feature
here — the HTTP servers, the response cache, the circuit breaker and the
Prometheus exposition format — is built on the Go standard library. No vendored
or copied code from any other project is included, and the `go.mod` files
contain no `require` directives.

The observability stack is *referenced*, not redistributed: `compose.yaml`
points at published images that Docker pulls at run time, and none of their
source is contained in this repository.

| Component | Version | Licence | How this project uses it |
| --- | --- | --- | --- |
| Go standard library | 1.24.7 | BSD-3-Clause | compiled into the four service binaries |
| Alpine Linux | 3.21 | MIT (bundles musl, MIT; BusyBox, GPL-2.0) | runtime base image |
| Prometheus | v3.1.0 | Apache-2.0 | pulled as a published image, unmodified |
| Grafana | 11.5.2 | AGPL-3.0 | pulled as a published image, unmodified |

Grafana's AGPL-3.0 terms attach to Grafana itself, not to this repository: no
Grafana source is included or modified here. The dashboard definition in
`observability/grafana/dashboards/` is this project's own configuration, as are
the Prometheus scrape config and the provisioning files.
