package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// testProxy builds a sidecar in front of the given upstream handler.
func testProxy(t *testing.T, upstream http.Handler, tweak func(*Config)) (*Proxy, *Registry) {
	t.Helper()
	server := httptest.NewServer(upstream)
	t.Cleanup(server.Close)

	cfg := Config{
		ServiceName:      "test",
		UpstreamURL:      server.URL,
		Timeout:          2 * time.Second,
		CacheEnabled:     true,
		CacheTTL:         time.Minute,
		CachePrefixes:    []string{"/products"},
		CacheMaxEntries:  64,
		ServeStale:       true,
		RetryMaxAttempts: 3,
		RetryBaseBackoff: time.Millisecond,
		BreakerEnabled:   true,
		BreakerThreshold: 5,
		BreakerCooldown:  50 * time.Millisecond,
		BreakerProbes:    1,
		// Mirrors the production default: management traffic is never gated
		// by the breaker.
		BreakerExemptPrefixes: []string{"/admin"},
	}
	if tweak != nil {
		tweak(&cfg)
	}
	reg := NewRegistry()
	return NewProxy(cfg, reg, discardLogger()), reg
}

func doGet(p *Proxy, path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

func TestProxyCacheHitDoesNotReachUpstream(t *testing.T) {
	var calls atomic.Int64
	p, _ := testProxy(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"p-1001"}`))
	}), nil)

	first := doGet(p, "/products/p-1001")
	if first.Code != http.StatusOK {
		t.Fatalf("first request status = %d, want 200", first.Code)
	}
	if got := first.Header().Get("X-Cache"); got != "MISS" {
		t.Fatalf("first request X-Cache = %q, want MISS", got)
	}

	second := doGet(p, "/products/p-1001")
	if got := second.Header().Get("X-Cache"); got != "HIT" {
		t.Fatalf("second request X-Cache = %q, want HIT", got)
	}
	if second.Body.String() != first.Body.String() {
		t.Fatal("cached body differs from the original response")
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("upstream was called %d times, want 1", n)
	}
}

func TestProxyBypassesCacheForNonCacheablePaths(t *testing.T) {
	var calls atomic.Int64
	p, _ := testProxy(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}), nil)

	for i := 0; i < 3; i++ {
		rec := doGet(p, "/healthz")
		if got := rec.Header().Get("X-Cache"); got != "BYPASS" {
			t.Fatalf("request %d: X-Cache = %q, want BYPASS", i, got)
		}
	}
	if n := calls.Load(); n != 3 {
		t.Fatalf("upstream was called %d times, want 3", n)
	}
}

func TestProxyRetriesServerErrorsThenSucceeds(t *testing.T) {
	var calls atomic.Int64
	p, reg := testProxy(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) < 3 {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"boom"}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"p-1001"}`))
	}), nil)

	rec := doGet(p, "/products/p-1001")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 after retries", rec.Code)
	}
	if got := rec.Header().Get("X-Upstream-Attempts"); got != "3" {
		t.Fatalf("X-Upstream-Attempts = %q, want 3", got)
	}
	if n := calls.Load(); n != 3 {
		t.Fatalf("upstream was called %d times, want 3", n)
	}
	assertMetric(t, reg, `sidecar_upstream_retries_total{service="test"} 2`)
}

func TestProxyDoesNotRetryNonIdempotentRequests(t *testing.T) {
	var calls atomic.Int64
	p, _ := testProxy(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}), nil)

	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/admin/fail?rate=1", nil))

	if n := calls.Load(); n != 1 {
		t.Fatalf("POST was sent %d times, want 1: replaying it could duplicate a side effect", n)
	}
}

func TestProxyServesStaleWhenUpstreamFails(t *testing.T) {
	var healthy atomic.Bool
	healthy.Store(true)
	p, _ := testProxy(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !healthy.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"id":"p-1001","price":149}`))
	}), func(c *Config) {
		c.CacheTTL = 30 * time.Millisecond
	})

	warm := doGet(p, "/products/p-1001")
	if warm.Code != http.StatusOK {
		t.Fatalf("warm-up status = %d, want 200", warm.Code)
	}

	healthy.Store(false)
	time.Sleep(60 * time.Millisecond) // let the entry go stale

	rec := doGet(p, "/products/p-1001")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 served from a stale entry", rec.Code)
	}
	if got := rec.Header().Get("X-Cache"); got != "STALE" {
		t.Fatalf("X-Cache = %q, want STALE", got)
	}
	if rec.Body.String() != warm.Body.String() {
		t.Fatal("stale body should match the last good response")
	}
}

func TestProxyReturnsBadGatewayWithoutAnyCachedCopy(t *testing.T) {
	p, _ := testProxy(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"boom"}`))
	}), nil)

	rec := doGet(p, "/products/p-9999")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want the upstream 500 passed through", rec.Code)
	}
}

func TestProxyOpensBreakerAndShortCircuits(t *testing.T) {
	var calls atomic.Int64
	p, reg := testProxy(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}), func(c *Config) {
		c.BreakerThreshold = 3
		c.RetryMaxAttempts = 1
		c.ServeStale = false
		c.BreakerCooldown = time.Hour // stay open for the rest of the test
	})

	// Three failures trip the breaker.
	for i := 0; i < 3; i++ {
		doGet(p, "/products/p-1001")
	}
	if got := p.Breaker().State(); got != StateOpen {
		t.Fatalf("breaker state = %v, want open", got)
	}

	before := calls.Load()
	rec := doGet(p, "/products/p-1001")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 while the breaker is open", rec.Code)
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Fatal("a 503 from an open breaker should carry Retry-After")
	}
	if after := calls.Load(); after != before {
		t.Fatalf("upstream was called %d extra times while the breaker was open", after-before)
	}
	assertMetric(t, reg, `sidecar_breaker_state{service="test"} 2`)
	assertMetric(t, reg, `sidecar_breaker_short_circuits_total{service="test"} 1`)
}

func TestProxyBreakerClosesAfterRecovery(t *testing.T) {
	var healthy atomic.Bool
	p, _ := testProxy(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !healthy.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}), func(c *Config) {
		c.BreakerThreshold = 2
		c.RetryMaxAttempts = 1
		c.ServeStale = false
		c.CacheEnabled = false
		c.BreakerCooldown = 20 * time.Millisecond
		c.BreakerProbes = 1
	})

	for i := 0; i < 2; i++ {
		doGet(p, "/products/p-1001")
	}
	if got := p.Breaker().State(); got != StateOpen {
		t.Fatalf("breaker state = %v, want open", got)
	}

	healthy.Store(true)
	time.Sleep(40 * time.Millisecond) // cooldown elapses

	rec := doGet(p, "/products/p-1001")
	if rec.Code != http.StatusOK {
		t.Fatalf("probe status = %d, want 200", rec.Code)
	}
	if got := p.Breaker().State(); got != StateClosed {
		t.Fatalf("breaker state = %v, want closed after a successful probe", got)
	}
}

// A broken application has to stay reachable for the request that repairs it.
// If the breaker gated /admin too, an open breaker would be a dead end and the
// only way out would be restarting the container.
func TestProxyManagementPathsAreNotGatedByBreaker(t *testing.T) {
	var adminCalls atomic.Int64
	p, _ := testProxy(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/admin") {
			adminCalls.Add(1)
			_, _ = w.Write([]byte(`{"fail_rate":0}`))
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
	}), func(c *Config) {
		c.BreakerThreshold = 3
		c.RetryMaxAttempts = 1
		c.ServeStale = false
		c.BreakerCooldown = time.Hour
	})

	for i := 0; i < 3; i++ {
		doGet(p, "/products/p-1001")
	}
	if got := p.Breaker().State(); got != StateOpen {
		t.Fatalf("breaker state = %v, want open", got)
	}

	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/admin/fail?rate=0", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("admin request status = %d, want 200 even with the breaker open", rec.Code)
	}
	if n := adminCalls.Load(); n != 1 {
		t.Fatalf("application received %d admin calls, want 1", n)
	}

	// Data-plane traffic must still be short-circuited.
	if got := doGet(p, "/products/p-1001").Code; got != http.StatusServiceUnavailable {
		t.Fatalf("data plane status = %d, want 503 while the breaker is open", got)
	}
}

func TestProxyReportsAttemptCountOnFailure(t *testing.T) {
	p, _ := testProxy(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}), func(c *Config) {
		c.ServeStale = false
	})

	rec := doGet(p, "/products/p-1001")
	if got := rec.Header().Get("X-Upstream-Attempts"); got != "3" {
		t.Fatalf("X-Upstream-Attempts = %q, want 3 on a fully failed request", got)
	}
}

func TestProxyCollapsesConcurrentMisses(t *testing.T) {
	var calls atomic.Int64
	p, _ := testProxy(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		time.Sleep(80 * time.Millisecond)
		_, _ = w.Write([]byte(`{"id":"p-1001"}`))
	}), nil)

	const clients = 12
	var start, done sync.WaitGroup
	start.Add(1)
	done.Add(clients)
	codes := make([]int, clients)

	for i := 0; i < clients; i++ {
		go func(i int) {
			defer done.Done()
			start.Wait()
			codes[i] = doGet(p, "/products/p-1001").Code
		}(i)
	}
	start.Done()
	done.Wait()

	if n := calls.Load(); n != 1 {
		t.Fatalf("upstream was called %d times for %d concurrent clients, want 1", n, clients)
	}
	for i, c := range codes {
		if c != http.StatusOK {
			t.Fatalf("client %d got status %d, want 200", i, c)
		}
	}
}

func TestProxyPropagatesAndGeneratesRequestID(t *testing.T) {
	seen := make(chan string, 2)
	p, _ := testProxy(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- r.Header.Get("X-Request-Id")
		_, _ = w.Write([]byte(`{}`))
	}), nil)

	// Generated when the client does not supply one.
	rec := doGet(p, "/products/p-1001")
	got := <-seen
	if got == "" {
		t.Fatal("sidecar should generate a correlation id for the upstream")
	}
	if rec.Header().Get("X-Request-Id") != got {
		t.Fatal("the response should echo the same correlation id")
	}

	// Preserved when the client does supply one.
	rec2 := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/products/p-2002", nil)
	req.Header.Set("X-Request-Id", "trace-abc")
	p.ServeHTTP(rec2, req)
	if got := <-seen; got != "trace-abc" {
		t.Fatalf("upstream saw request id %q, want the client's trace-abc", got)
	}
	if rec2.Header().Get("X-Request-Id") != "trace-abc" {
		t.Fatal("the client's correlation id should be echoed back unchanged")
	}
}

func TestProxyAddsSidecarHeaders(t *testing.T) {
	p, _ := testProxy(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Forwarded-By") == "" {
			t.Error("upstream did not receive X-Forwarded-By")
		}
		_, _ = w.Write([]byte(`{}`))
	}), nil)

	rec := doGet(p, "/products/p-1001")
	if got := rec.Header().Get("X-Sidecar"); got != "test" {
		t.Fatalf("X-Sidecar = %q, want test", got)
	}
}

func TestProxyRecordsRequestMetrics(t *testing.T) {
	p, reg := testProxy(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	}), nil)

	doGet(p, "/products/p-1001")
	doGet(p, "/products/p-2002")

	// Both ids collapse into one route label, so cardinality stays bounded.
	assertMetric(t, reg, `sidecar_requests_total{code="200",method="GET",route="/products/{id}",service="test"} 2`)
	assertMetric(t, reg, `sidecar_cache_events_total{result="miss",service="test"} 2`)
}

func assertMetric(t *testing.T, reg *Registry, want string) {
	t.Helper()
	out := render(t, reg)
	if !containsLine(out, want) {
		t.Fatalf("metrics missing %q\ngot:\n%s", want, out)
	}
}

func containsLine(haystack, needle string) bool {
	for _, line := range splitLines(haystack) {
		if line == needle {
			return true
		}
	}
	return false
}

func splitLines(s string) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}
