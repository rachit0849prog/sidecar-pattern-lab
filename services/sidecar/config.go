package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config is the whole behaviour of the sidecar, driven entirely by environment
// variables. That is what makes one image reusable for several applications:
// the catalog and reviews services run the same binary with different values.
type Config struct {
	ServiceName string        // label used in metrics and logs
	ListenAddr  string        // where the sidecar accepts client traffic
	UpstreamURL string        // the local application, normally on loopback
	Timeout     time.Duration // per-attempt upstream timeout

	CacheEnabled    bool
	CacheTTL        time.Duration
	CachePrefixes   []string // only these path prefixes are cacheable
	CacheMaxEntries int
	ServeStale      bool // serve an expired entry when upstream is unhealthy

	RetryMaxAttempts int
	RetryBaseBackoff time.Duration

	BreakerEnabled   bool
	BreakerThreshold int           // consecutive failures before opening
	BreakerCooldown  time.Duration // how long to stay open
	BreakerProbes    int           // successes in half-open before closing

	// BreakerExemptPrefixes are management ("control plane") paths that the
	// breaker must never block. Without this, an open breaker would also
	// reject the very request that repairs the application, and the only way
	// out would be a restart. Envoy keeps its admin interface separate for
	// the same reason.
	BreakerExemptPrefixes []string
}

// LoadConfig reads the configuration from the environment, applying the
// defaults that make the demo work out of the box.
func LoadConfig() (Config, error) {
	c := Config{
		ServiceName:      envStr("SERVICE_NAME", "unknown"),
		ListenAddr:       envStr("LISTEN_ADDR", "0.0.0.0:8080"),
		UpstreamURL:      envStr("UPSTREAM_URL", "http://127.0.0.1:8081"),
		Timeout:          envDur("UPSTREAM_TIMEOUT", 2*time.Second),
		CacheEnabled:     envBool("CACHE_ENABLED", true),
		CacheTTL:         envDur("CACHE_TTL", 15*time.Second),
		CachePrefixes:    envList("CACHE_PATH_PREFIXES", "/"),
		CacheMaxEntries:  envInt("CACHE_MAX_ENTRIES", 1024),
		ServeStale:       envBool("SERVE_STALE_ON_ERROR", true),
		RetryMaxAttempts: envInt("RETRY_MAX_ATTEMPTS", 3),
		RetryBaseBackoff: envDur("RETRY_BASE_BACKOFF", 50*time.Millisecond),
		BreakerEnabled:   envBool("BREAKER_ENABLED", true),
		BreakerThreshold: envInt("BREAKER_FAILURE_THRESHOLD", 5),
		BreakerCooldown:  envDur("BREAKER_COOLDOWN", 10*time.Second),
		BreakerProbes:    envInt("BREAKER_HALF_OPEN_PROBES", 2),

		BreakerExemptPrefixes: envList("BREAKER_EXEMPT_PATH_PREFIXES", "/admin"),
	}
	return c, c.validate()
}

func (c Config) validate() error {
	if !strings.HasPrefix(c.UpstreamURL, "http://") && !strings.HasPrefix(c.UpstreamURL, "https://") {
		return fmt.Errorf("UPSTREAM_URL must start with http:// or https://, got %q", c.UpstreamURL)
	}
	if c.RetryMaxAttempts < 1 {
		return fmt.Errorf("RETRY_MAX_ATTEMPTS must be at least 1, got %d", c.RetryMaxAttempts)
	}
	if c.BreakerThreshold < 1 {
		return fmt.Errorf("BREAKER_FAILURE_THRESHOLD must be at least 1, got %d", c.BreakerThreshold)
	}
	if c.BreakerProbes < 1 {
		return fmt.Errorf("BREAKER_HALF_OPEN_PROBES must be at least 1, got %d", c.BreakerProbes)
	}
	if c.CacheMaxEntries < 1 {
		return fmt.Errorf("CACHE_MAX_ENTRIES must be at least 1, got %d", c.CacheMaxEntries)
	}
	return nil
}

// Summary is logged once at startup so the operator can see, in the container
// log, exactly which features this instance has enabled.
func (c Config) Summary() string {
	return fmt.Sprintf(
		"service=%s listen=%s upstream=%s timeout=%s cache=%t ttl=%s cache_paths=%s stale=%t "+
			"retries=%d backoff=%s breaker=%t threshold=%d cooldown=%s probes=%d breaker_exempt=%s",
		c.ServiceName, c.ListenAddr, c.UpstreamURL, c.Timeout, c.CacheEnabled, c.CacheTTL,
		strings.Join(c.CachePrefixes, "|"), c.ServeStale, c.RetryMaxAttempts, c.RetryBaseBackoff,
		c.BreakerEnabled, c.BreakerThreshold, c.BreakerCooldown, c.BreakerProbes,
		strings.Join(c.BreakerExemptPrefixes, "|"),
	)
}

func envStr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func envInt(key string, fallback int) int {
	if v, err := strconv.Atoi(envStr(key, "")); err == nil {
		return v
	}
	return fallback
}

func envBool(key string, fallback bool) bool {
	if v, err := strconv.ParseBool(envStr(key, "")); err == nil {
		return v
	}
	return fallback
}

func envDur(key string, fallback time.Duration) time.Duration {
	if v, err := time.ParseDuration(envStr(key, "")); err == nil {
		return v
	}
	return fallback
}

func envList(key, fallback string) []string {
	raw := envStr(key, fallback)
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
