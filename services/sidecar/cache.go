package main

import (
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// entry is one cached upstream response.
type entry struct {
	status    int
	header    http.Header
	body      []byte
	storedAt  time.Time
	expiresAt time.Time
}

// Age reports how long ago the entry was stored.
func (e *entry) Age(now time.Time) time.Duration { return now.Sub(e.storedAt) }

// Fresh reports whether the entry may still be served as a normal cache hit.
func (e *entry) Fresh(now time.Time) bool { return now.Before(e.expiresAt) }

// Cache is a TTL response cache with request collapsing.
//
// Expired entries are kept rather than dropped: when the upstream is failing,
// the sidecar can still answer from a stale copy. That turns the cache into a
// resilience feature, not just a speed-up, which is one of the points the lab
// demonstrates.
type Cache struct {
	ttl        time.Duration
	maxEntries int
	now        func() time.Time // injectable for tests

	mu      sync.RWMutex
	entries map[string]*entry

	// inflight collapses concurrent misses for the same key into a single
	// upstream request ("request collapsing" / singleflight). Without it, a
	// burst of traffic on a cold cache stampedes the application.
	flightMu sync.Mutex
	inflight map[string]*flight
}

type flight struct {
	wg  sync.WaitGroup
	res *response
	err error
}

// NewCache builds an empty cache. A ttl of zero disables freshness entirely.
func NewCache(ttl time.Duration, maxEntries int) *Cache {
	return &Cache{
		ttl:        ttl,
		maxEntries: maxEntries,
		now:        time.Now,
		entries:    map[string]*entry{},
		inflight:   map[string]*flight{},
	}
}

// Key builds the cache key. Method, path and the sorted query string are all
// part of it; sorting means ?a=1&b=2 and ?b=2&a=1 share one entry.
func (c *Cache) Key(r *http.Request) string {
	q := r.URL.Query()
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var sb strings.Builder
	sb.WriteString(r.Method)
	sb.WriteByte(' ')
	sb.WriteString(r.URL.Path)
	for i, k := range keys {
		if i == 0 {
			sb.WriteByte('?')
		} else {
			sb.WriteByte('&')
		}
		values := append([]string(nil), q[k]...)
		sort.Strings(values)
		sb.WriteString(k)
		sb.WriteByte('=')
		sb.WriteString(strings.Join(values, ","))
	}
	return sb.String()
}

// Lookup returns the entry for a key, whether or not it is still fresh.
func (c *Cache) Lookup(key string) (*entry, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	e, ok := c.entries[key]
	return e, ok
}

// Store saves a response. Only successful, cacheable responses should get here.
func (c *Cache) Store(key string, res *response) {
	now := c.now()
	e := &entry{
		status:    res.status,
		header:    res.header.Clone(),
		body:      res.body,
		storedAt:  now,
		expiresAt: now.Add(c.ttl),
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) >= c.maxEntries {
		c.evictOldestLocked()
	}
	c.entries[key] = e
}

// evictOldestLocked drops the entry stored longest ago. A real cache would use
// an LRU list; with a bounded demo workload the simpler scan is honest and
// easier to read.
func (c *Cache) evictOldestLocked() {
	var oldestKey string
	var oldest time.Time
	for k, e := range c.entries {
		if oldestKey == "" || e.storedAt.Before(oldest) {
			oldestKey, oldest = k, e.storedAt
		}
	}
	if oldestKey != "" {
		delete(c.entries, oldestKey)
	}
}

// Len reports the number of entries, fresh and stale together.
func (c *Cache) Len() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.entries)
}

// Purge empties the cache and reports how many entries were removed.
func (c *Cache) Purge() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := len(c.entries)
	c.entries = map[string]*entry{}
	return n
}

// Do runs fn at most once per key for all callers that arrive while it is
// running. The second return value reports whether this caller was the leader
// that actually executed fn.
func (c *Cache) Do(key string, fn func() (*response, error)) (*response, bool, error) {
	c.flightMu.Lock()
	if f, ok := c.inflight[key]; ok {
		c.flightMu.Unlock()
		f.wg.Wait()
		return f.res, false, f.err
	}
	f := &flight{}
	f.wg.Add(1)
	c.inflight[key] = f
	c.flightMu.Unlock()

	f.res, f.err = fn()
	f.wg.Done()

	c.flightMu.Lock()
	delete(c.inflight, key)
	c.flightMu.Unlock()

	return f.res, true, f.err
}

// Cacheable decides whether a request may be served from, or stored in, the
// cache. Only safe methods qualify, and only configured path prefixes.
func Cacheable(r *http.Request, prefixes []string) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	if r.Header.Get("Cache-Control") == "no-cache" {
		return false
	}
	for _, p := range prefixes {
		if strings.HasPrefix(r.URL.Path, p) {
			return true
		}
	}
	return false
}
