package main

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func TestCacheKeyIgnoresQueryOrder(t *testing.T) {
	c := NewCache(time.Minute, 10)
	a := httptest.NewRequest(http.MethodGet, "/products?b=2&a=1", nil)
	b := httptest.NewRequest(http.MethodGet, "/products?a=1&b=2", nil)

	if c.Key(a) != c.Key(b) {
		t.Fatalf("keys differ: %q vs %q", c.Key(a), c.Key(b))
	}
}

func TestCacheKeySeparatesPathsAndMethods(t *testing.T) {
	c := NewCache(time.Minute, 10)
	get := httptest.NewRequest(http.MethodGet, "/products/p-1", nil)
	other := httptest.NewRequest(http.MethodGet, "/products/p-2", nil)
	head := httptest.NewRequest(http.MethodHead, "/products/p-1", nil)

	if c.Key(get) == c.Key(other) {
		t.Fatal("different paths must not share a key")
	}
	if c.Key(get) == c.Key(head) {
		t.Fatal("different methods must not share a key")
	}
}

func TestCacheFreshnessAndStaleRetention(t *testing.T) {
	c := NewCache(20*time.Millisecond, 10)
	c.Store("k", &response{status: 200, header: http.Header{}, body: []byte("v")})

	e, ok := c.Lookup("k")
	if !ok || !e.Fresh(time.Now()) {
		t.Fatal("entry should be present and fresh right after storing")
	}

	time.Sleep(40 * time.Millisecond)

	e, ok = c.Lookup("k")
	if !ok {
		t.Fatal("expired entries must be retained so they can be served stale")
	}
	if e.Fresh(time.Now()) {
		t.Fatal("entry should no longer be fresh")
	}
}

func TestCacheEvictsOldestWhenFull(t *testing.T) {
	c := NewCache(time.Minute, 2)
	c.Store("first", &response{status: 200, header: http.Header{}, body: []byte("1")})
	time.Sleep(2 * time.Millisecond)
	c.Store("second", &response{status: 200, header: http.Header{}, body: []byte("2")})
	time.Sleep(2 * time.Millisecond)
	c.Store("third", &response{status: 200, header: http.Header{}, body: []byte("3")})

	if c.Len() > 2 {
		t.Fatalf("cache holds %d entries, want at most 2", c.Len())
	}
	if _, ok := c.Lookup("first"); ok {
		t.Fatal("the oldest entry should have been evicted")
	}
	if _, ok := c.Lookup("third"); !ok {
		t.Fatal("the newest entry should be present")
	}
}

func TestCachePurge(t *testing.T) {
	c := NewCache(time.Minute, 10)
	c.Store("a", &response{status: 200, header: http.Header{}, body: nil})
	c.Store("b", &response{status: 200, header: http.Header{}, body: nil})

	if removed := c.Purge(); removed != 2 {
		t.Fatalf("purged %d entries, want 2", removed)
	}
	if c.Len() != 0 {
		t.Fatalf("cache length after purge = %d, want 0", c.Len())
	}
}

func TestCacheDoCollapsesConcurrentCallers(t *testing.T) {
	c := NewCache(time.Minute, 10)
	var calls int
	var mu sync.Mutex

	const callers = 20
	var start, done sync.WaitGroup
	start.Add(1)
	done.Add(callers)

	leaders := make([]bool, callers)
	for i := 0; i < callers; i++ {
		go func(i int) {
			defer done.Done()
			start.Wait()
			_, leader, _ := c.Do("same-key", func() (*response, error) {
				mu.Lock()
				calls++
				mu.Unlock()
				time.Sleep(50 * time.Millisecond)
				return &response{status: 200, header: http.Header{}, body: []byte("x")}, nil
			})
			leaders[i] = leader
		}(i)
	}
	start.Done()
	done.Wait()

	if calls != 1 {
		t.Fatalf("upstream function ran %d times, want 1 (request collapsing)", calls)
	}
	nLeaders := 0
	for _, l := range leaders {
		if l {
			nLeaders++
		}
	}
	if nLeaders != 1 {
		t.Fatalf("%d callers reported as leader, want exactly 1", nLeaders)
	}
}

func TestCacheable(t *testing.T) {
	prefixes := []string{"/products", "/reviews"}
	cases := []struct {
		name   string
		method string
		path   string
		header http.Header
		want   bool
	}{
		{"get on cacheable prefix", http.MethodGet, "/products/p-1", nil, true},
		{"head on cacheable prefix", http.MethodHead, "/products", nil, true},
		{"post is never cacheable", http.MethodPost, "/products", nil, false},
		{"path outside the prefixes", http.MethodGet, "/admin/fail", nil, false},
		{"client opted out via Cache-Control", http.MethodGet, "/products", http.Header{"Cache-Control": {"no-cache"}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(tc.method, tc.path, nil)
			for k, vs := range tc.header {
				for _, v := range vs {
					r.Header.Add(k, v)
				}
			}
			if got := Cacheable(r, prefixes); got != tc.want {
				t.Fatalf("Cacheable(%s %s) = %t, want %t", tc.method, tc.path, got, tc.want)
			}
		})
	}
}
