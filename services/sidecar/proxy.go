package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// maxRequestBody bounds how much of a client request body the sidecar buffers.
// Buffering is required because a retry has to replay the body.
const maxRequestBody = 1 << 20 // 1 MiB

// hopByHopHeaders must not be forwarded by a proxy (RFC 9110, section 7.6.1).
var hopByHopHeaders = []string{
	"Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization",
	"Te", "Trailer", "Transfer-Encoding", "Upgrade",
}

// response is a fully buffered upstream response. The sidecar buffers rather
// than streams because it needs the complete body to cache it and to be able
// to retry a failed attempt.
type response struct {
	status   int
	header   http.Header
	body     []byte
	attempts int
}

// Proxy is the sidecar's request handler: it owns the cache, the circuit
// breaker, the retry policy and the metrics for one upstream application.
type Proxy struct {
	cfg     Config
	cache   *Cache
	breaker *Breaker
	metrics *Registry
	client  *http.Client
	log     *slog.Logger
}

// NewProxy wires the sidecar together.
func NewProxy(cfg Config, reg *Registry, logger *slog.Logger) *Proxy {
	p := &Proxy{
		cfg:     cfg,
		cache:   NewCache(cfg.CacheTTL, cfg.CacheMaxEntries),
		breaker: NewBreaker(cfg.BreakerThreshold, cfg.BreakerCooldown, cfg.BreakerProbes),
		metrics: reg,
		log:     logger,
		client: &http.Client{
			Timeout: cfg.Timeout,
			Transport: &http.Transport{
				MaxIdleConns:        64,
				MaxIdleConnsPerHost: 32,
				IdleConnTimeout:     30 * time.Second,
			},
		},
	}
	p.breaker.onTransition = func(from, to BreakerState) {
		p.log.Warn("circuit breaker state change",
			slog.String("from", from.String()), slog.String("to", to.String()))
		p.metrics.Inc("sidecar_breaker_transitions_total", "service", cfg.ServiceName, "to", to.String())
		p.metrics.SetGauge("sidecar_breaker_state", float64(to), "service", cfg.ServiceName)
	}
	// Initialise the series that would otherwise only appear after their first
	// event. Without this a dashboard shows "No data" instead of zero, and
	// rate() has no baseline to work from until the first failure happens.
	p.metrics.SetGauge("sidecar_breaker_state", float64(StateClosed), "service", cfg.ServiceName)
	p.metrics.SetGauge("sidecar_cache_entries", 0, "service", cfg.ServiceName)
	p.metrics.Add("sidecar_upstream_retries_total", 0, "service", cfg.ServiceName)
	p.metrics.Add("sidecar_breaker_short_circuits_total", 0, "service", cfg.ServiceName)
	return p
}

// Breaker exposes the circuit breaker so the health endpoint can report it.
func (p *Proxy) Breaker() *Breaker { return p.breaker }

// Cache exposes the response cache so the admin endpoints can inspect it.
func (p *Proxy) Cache() *Cache { return p.cache }

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	requestID := r.Header.Get("X-Request-Id")
	if requestID == "" {
		requestID = newRequestID()
	}
	route := normalizeRoute(r.URL.Path)

	body, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBody))
	if err != nil {
		p.respond(w, r, start, requestID, route, &response{
			status: http.StatusBadRequest,
			header: jsonHeader(),
			body:   []byte(`{"error":"could not read request body"}`),
		}, "bypass")
		return
	}
	_ = r.Body.Close()

	cacheable := p.cfg.CacheEnabled && Cacheable(r, p.cfg.CachePrefixes)
	key := p.cache.Key(r)

	// 1. A fresh cache hit never touches the application at all.
	if cacheable {
		if e, ok := p.cache.Lookup(key); ok && e.Fresh(time.Now()) {
			p.respond(w, r, start, requestID, route, fromEntry(e, time.Now()), "hit")
			return
		}
	}

	// 2. Otherwise go upstream. For cacheable requests, collapse concurrent
	//    misses so a cold cache cannot stampede the application.
	var res *response
	var leader bool
	if cacheable {
		res, leader, err = p.cache.Do(key, func() (*response, error) {
			return p.forward(r, body, route, requestID)
		})
	} else {
		res, leader, err = func() (*response, bool, error) {
			out, ferr := p.forward(r, body, route, requestID)
			return out, true, ferr
		}()
	}

	// 3. Upstream failed. If we hold a stale copy, serve that instead of an
	//    error: a slightly old answer beats no answer.
	if err != nil {
		if cacheable && p.cfg.ServeStale {
			if e, ok := p.cache.Lookup(key); ok {
				p.log.Warn("serving stale cache entry",
					slog.String("request_id", requestID),
					slog.String("route", route),
					slog.String("reason", err.Error()),
					slog.Duration("age", e.Age(time.Now())))
				p.respond(w, r, start, requestID, route, fromEntry(e, time.Now()), "stale")
				return
			}
		}
		if res == nil {
			res = errorResponse(err)
		}
		p.respond(w, r, start, requestID, route, res, cacheLabel(cacheable, "miss"))
		return
	}

	// 4. Store successful responses for next time.
	if cacheable && leader && res.status == http.StatusOK {
		p.cache.Store(key, res)
		p.metrics.Inc("sidecar_cache_events_total", "service", p.cfg.ServiceName, "result", "store")
		p.metrics.SetGauge("sidecar_cache_entries", float64(p.cache.Len()), "service", p.cfg.ServiceName)
	}

	label := "miss"
	switch {
	case !cacheable:
		label = "bypass"
	case !leader:
		label = "collapsed"
	}
	p.respond(w, r, start, requestID, route, res, label)
}

// forward sends the request to the local application, applying the circuit
// breaker and the retry policy. On failure it returns both a client-facing
// error response and the error itself, so the caller can decide whether to
// serve a stale cache entry instead.
func (p *Proxy) forward(r *http.Request, body []byte, route, requestID string) (*response, error) {
	idempotent := r.Method == http.MethodGet || r.Method == http.MethodHead

	// Management traffic is never gated by the breaker: an open breaker must
	// not block the request that fixes the application.
	breakerActive := p.cfg.BreakerEnabled && !hasAnyPrefix(r.URL.Path, p.cfg.BreakerExemptPrefixes)
	attempts := p.cfg.RetryMaxAttempts
	if !idempotent {
		// Replaying a POST could duplicate a side effect, so it is sent once.
		attempts = 1
	}

	var lastErr error
	attemptsMade := 0
	for attempt := 1; attempt <= attempts; attempt++ {
		if breakerActive && !p.breaker.Allow() {
			p.metrics.Inc("sidecar_breaker_short_circuits_total", "service", p.cfg.ServiceName)
			p.log.Warn("request short-circuited by open breaker",
				slog.String("request_id", requestID), slog.String("route", route))
			out := errorResponse(ErrBreakerOpen)
			out.attempts = attemptsMade
			return out, ErrBreakerOpen
		}
		attemptsMade = attempt

		attemptStart := time.Now()
		res, err := p.attempt(r, body, requestID)
		elapsed := time.Since(attemptStart).Seconds()
		p.metrics.Observe("sidecar_upstream_duration_seconds", elapsed, "service", p.cfg.ServiceName, "route", route)

		switch {
		case err != nil:
			lastErr = err
			p.recordUpstream("error")
		case res.status >= http.StatusInternalServerError:
			lastErr = &upstreamStatusError{status: res.status, body: res.body}
			p.recordUpstream("server_error")
		default:
			p.recordUpstream("success")
			if breakerActive {
				p.breaker.Success()
			}
			res.attempts = attempt
			return res, nil
		}

		if breakerActive {
			p.breaker.Failure()
		}
		p.log.Warn("upstream attempt failed",
			slog.String("request_id", requestID),
			slog.String("route", route),
			slog.Int("attempt", attempt),
			slog.Int("max_attempts", attempts),
			slog.String("error", lastErr.Error()))

		if attempt < attempts {
			p.metrics.Inc("sidecar_upstream_retries_total", "service", p.cfg.ServiceName)
			time.Sleep(backoff(p.cfg.RetryBaseBackoff, attempt))
		}
	}

	out := errorResponse(lastErr)
	out.attempts = attemptsMade
	return out, lastErr
}

// attempt performs exactly one upstream HTTP call.
func (p *Proxy) attempt(r *http.Request, body []byte, requestID string) (*response, error) {
	ctx, cancel := context.WithTimeout(r.Context(), p.cfg.Timeout)
	defer cancel()

	target := strings.TrimRight(p.cfg.UpstreamURL, "/") + r.URL.RequestURI()
	req, err := http.NewRequestWithContext(ctx, r.Method, target, strings.NewReader(string(body)))
	if err != nil {
		return nil, err
	}
	copyHeaders(req.Header, r.Header)
	stripHopByHop(req.Header)
	// Propagating the correlation id is what makes a request traceable across
	// every hop, and the application does not have to know about it.
	req.Header.Set("X-Request-Id", requestID)
	req.Header.Set("X-Forwarded-By", "sidecar/"+p.cfg.ServiceName)

	resp, err := p.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	header := resp.Header.Clone()
	stripHopByHop(header)
	return &response{status: resp.StatusCode, header: header, body: data}, nil
}

// respond writes the final response and records metrics and the access log.
// Every request leaves through here, so there is exactly one place where
// observability happens.
func (p *Proxy) respond(w http.ResponseWriter, r *http.Request, start time.Time,
	requestID, route string, res *response, cacheResult string) {

	now := time.Now()
	for k, vs := range res.header {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.Header().Set("X-Request-Id", requestID)
	w.Header().Set("X-Sidecar", p.cfg.ServiceName)
	w.Header().Set("X-Cache", strings.ToUpper(cacheResult))
	if res.attempts > 0 {
		w.Header().Set("X-Upstream-Attempts", strconv.Itoa(res.attempts))
	}
	if res.status == http.StatusServiceUnavailable {
		w.Header().Set("Retry-After", strconv.Itoa(int(p.cfg.BreakerCooldown.Seconds())))
	}
	w.WriteHeader(res.status)
	if r.Method != http.MethodHead {
		if _, err := w.Write(res.body); err != nil {
			p.log.Error("writing response failed",
				slog.String("request_id", requestID), slog.String("error", err.Error()))
		}
	}

	duration := now.Sub(start)
	code := strconv.Itoa(res.status)
	p.metrics.Inc("sidecar_requests_total",
		"service", p.cfg.ServiceName, "method", r.Method, "route", route, "code", code)
	p.metrics.Observe("sidecar_request_duration_seconds",
		duration.Seconds(), "service", p.cfg.ServiceName, "route", route)
	p.metrics.Inc("sidecar_cache_events_total",
		"service", p.cfg.ServiceName, "result", cacheResult)

	p.log.Info("request",
		slog.String("request_id", requestID),
		slog.String("method", r.Method),
		slog.String("path", r.URL.Path),
		slog.String("route", route),
		slog.Int("status", res.status),
		slog.Int64("duration_ms", duration.Milliseconds()),
		slog.String("cache", cacheResult),
		slog.Int("upstream_attempts", res.attempts),
		slog.String("breaker", p.breaker.State().String()),
		slog.Int("bytes", len(res.body)),
		slog.String("client_ip", clientIP(r)),
	)
}

func (p *Proxy) recordUpstream(outcome string) {
	p.metrics.Inc("sidecar_upstream_requests_total", "service", p.cfg.ServiceName, "outcome", outcome)
}

// upstreamStatusError marks a 5xx response as a failure for retry and breaker
// purposes while keeping the original body for the client.
type upstreamStatusError struct {
	status int
	body   []byte
}

func (e *upstreamStatusError) Error() string {
	return "upstream returned status " + strconv.Itoa(e.status)
}

// errorResponse turns a forwarding failure into a client-facing response.
func errorResponse(err error) *response {
	var statusErr *upstreamStatusError
	switch {
	case errors.Is(err, ErrBreakerOpen):
		return &response{
			status: http.StatusServiceUnavailable,
			header: jsonHeader(),
			body:   []byte(`{"error":"upstream unavailable: circuit breaker open","hint":"the sidecar stopped forwarding to give the application room to recover"}`),
		}
	case errors.As(err, &statusErr):
		return &response{status: statusErr.status, header: jsonHeader(), body: statusErr.body}
	case errors.Is(err, context.DeadlineExceeded):
		return &response{
			status: http.StatusGatewayTimeout,
			header: jsonHeader(),
			body:   []byte(`{"error":"upstream timed out"}`),
		}
	default:
		return &response{
			status: http.StatusBadGateway,
			header: jsonHeader(),
			body:   []byte(`{"error":"upstream request failed"}`),
		}
	}
}

func fromEntry(e *entry, now time.Time) *response {
	h := e.header.Clone()
	h.Set("X-Cache-Age", strconv.Itoa(int(e.Age(now).Seconds())))
	return &response{status: e.status, header: h, body: e.body}
}

func jsonHeader() http.Header {
	h := http.Header{}
	h.Set("Content-Type", "application/json; charset=utf-8")
	return h
}

// hasAnyPrefix reports whether path starts with any of the given prefixes.
func hasAnyPrefix(path string, prefixes []string) bool {
	for _, p := range prefixes {
		if p != "" && strings.HasPrefix(path, p) {
			return true
		}
	}
	return false
}

func cacheLabel(cacheable bool, label string) string {
	if !cacheable {
		return "bypass"
	}
	return label
}

// normalizeRoute collapses identifier-looking path segments into a placeholder
// so that /products/p-1001 and /products/p-1002 share one metric series.
// Without this, every product id would create its own time series and the
// cardinality of the metrics would grow without bound.
func normalizeRoute(path string) string {
	segments := strings.Split(path, "/")
	for i, s := range segments {
		if looksLikeID(s) {
			segments[i] = "{id}"
		}
	}
	route := strings.Join(segments, "/")
	if route == "" {
		return "/"
	}
	return route
}

func looksLikeID(segment string) bool {
	if segment == "" {
		return false
	}
	for _, r := range segment {
		if r >= '0' && r <= '9' {
			return true
		}
	}
	return len(segment) > 24
}

// backoff returns an exponentially growing delay with full jitter, which
// spreads retries out instead of synchronising every client on the same
// retry instant.
func backoff(base time.Duration, attempt int) time.Duration {
	d := base << (attempt - 1)
	if d > 2*time.Second {
		d = 2 * time.Second
	}
	if d <= 0 {
		return 0
	}
	n, err := rand.Int(rand.Reader, big.NewInt(int64(d)))
	if err != nil {
		return d
	}
	return time.Duration(n.Int64())
}

func copyHeaders(dst, src http.Header) {
	for k, vs := range src {
		for _, v := range vs {
			dst.Add(k, v)
		}
	}
}

func stripHopByHop(h http.Header) {
	// Anything named in Connection is hop-by-hop for this message.
	for _, name := range strings.Split(h.Get("Connection"), ",") {
		if name = strings.TrimSpace(name); name != "" {
			h.Del(name)
		}
	}
	for _, name := range hopByHopHeaders {
		h.Del(name)
	}
}

func clientIP(r *http.Request) string {
	if fwd := r.Header.Get("X-Forwarded-For"); fwd != "" {
		if i := strings.IndexByte(fwd, ','); i > 0 {
			return strings.TrimSpace(fwd[:i])
		}
		return strings.TrimSpace(fwd)
	}
	host, _, found := strings.Cut(r.RemoteAddr, ":")
	if !found {
		return r.RemoteAddr
	}
	return host
}

func newRequestID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "unknown"
	}
	return hex.EncodeToString(b[:])
}
