// Command catalog is the first core business service of the lab.
//
// It is deliberately "plain": it contains NO caching, NO metrics, NO request
// IDs, NO retries and NO structured logging. Every one of those cross-cutting
// concerns is added from the outside by the sidecar proxy. Keeping this file
// free of them is the whole point of the sidecar pattern, so please do not
// "improve" it by adding instrumentation here.
//
// It listens on loopback only (see CATALOG_ADDR). In the Compose setup the
// sidecar shares this container's network namespace, so the sidecar is the
// only thing that can reach it. Clients cannot bypass the sidecar.
package main

import (
	"encoding/json"
	"errors"
	"log"
	"math/rand"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Product is a single catalog entry.
type Product struct {
	ID    string  `json:"id"`
	Name  string  `json:"name"`
	Brand string  `json:"brand"`
	Price float64 `json:"price"`
	Stock int     `json:"stock"`
}

// store is a stand-in for a slow database. The latency is intentional: it is
// what makes the effect of the sidecar's response cache visible in the demo.
type store struct {
	mu       sync.RWMutex
	products map[string]Product
	order    []string

	// queries counts upstream "database" reads. The demo uses this to show
	// that a cache hit in the sidecar never reaches this service.
	queries atomic.Int64

	// failRate and latency are demo knobs driven by /admin/*. They let the
	// README show retries, circuit breaking and recovery without anybody
	// having to kill a container by hand.
	failRate atomic.Uint64 // parts per million, 0 = healthy
	latency  atomic.Int64  // extra milliseconds per read
}

func newStore() *store {
	s := &store{products: map[string]Product{}}
	seed := []Product{
		{ID: "p-1001", Name: "Mechanical Keyboard", Brand: "Kinesis", Price: 149.00, Stock: 34},
		{ID: "p-1002", Name: "27\" IPS Monitor", Brand: "Dell", Price: 329.50, Stock: 12},
		{ID: "p-1003", Name: "USB-C Dock", Brand: "Anker", Price: 89.99, Stock: 57},
		{ID: "p-1004", Name: "Noise Cancelling Headset", Brand: "Sony", Price: 279.00, Stock: 8},
		{ID: "p-1005", Name: "Webcam 1080p", Brand: "Logitech", Price: 64.90, Stock: 103},
	}
	for _, p := range seed {
		s.products[p.ID] = p
		s.order = append(s.order, p.ID)
	}
	s.latency.Store(450) // a slow service by default
	return s
}

var errInjected = errors.New("injected upstream failure")

// read simulates a database round trip: it is slow, and it can be made to fail
// on purpose for the failure/recovery demo.
func (s *store) read() error {
	s.queries.Add(1)
	if d := s.latency.Load(); d > 0 {
		// A little jitter, so latency histograms are not a single spike.
		jitter := time.Duration(rand.Int63n(d/4+1)) * time.Millisecond
		time.Sleep(time.Duration(d)*time.Millisecond + jitter)
	}
	if r := s.failRate.Load(); r > 0 && uint64(rand.Int63n(1_000_000)) < r {
		return errInjected
	}
	return nil
}

func (s *store) list() ([]Product, error) {
	if err := s.read(); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Product, 0, len(s.order))
	for _, id := range s.order {
		out = append(out, s.products[id])
	}
	return out, nil
}

func (s *store) get(id string) (Product, bool, error) {
	if err := s.read(); err != nil {
		return Product{}, false, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	p, ok := s.products[id]
	return p, ok, nil
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("catalog: encoding response failed: %v", err)
	}
}

func main() {
	addr := envOr("CATALOG_ADDR", "127.0.0.1:8081")
	s := newStore()
	mux := http.NewServeMux()

	// GET /products - the full catalog.
	mux.HandleFunc("GET /products", func(w http.ResponseWriter, r *http.Request) {
		products, err := s.list()
		if err != nil {
			log.Printf("catalog: list failed: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		log.Printf("catalog: served /products (%d items, db queries so far: %d)", len(products), s.queries.Load())
		writeJSON(w, http.StatusOK, map[string]any{"products": products, "count": len(products)})
	})

	// GET /products/{id} - a single entry.
	mux.HandleFunc("GET /products/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		p, ok, err := s.get(id)
		if err != nil {
			log.Printf("catalog: get %s failed: %v", id, err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such product: " + id})
			return
		}
		log.Printf("catalog: served /products/%s (db queries so far: %d)", id, s.queries.Load())
		writeJSON(w, http.StatusOK, p)
	})

	// GET /healthz - liveness for Compose and for the sidecar.
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"status":     "ok",
			"service":    "catalog",
			"db_queries": s.queries.Load(),
			"fail_rate":  float64(s.failRate.Load()) / 1_000_000,
			"latency_ms": s.latency.Load(),
		})
	})

	// POST /admin/fail?rate=0.0..1.0 - demo knob for the failure scenario.
	mux.HandleFunc("POST /admin/fail", func(w http.ResponseWriter, r *http.Request) {
		rate, err := strconv.ParseFloat(orDefault(r.URL.Query().Get("rate"), "0"), 64)
		if err != nil || rate < 0 || rate > 1 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "rate must be between 0 and 1"})
			return
		}
		s.failRate.Store(uint64(rate * 1_000_000))
		log.Printf("catalog: failure injection set to %.0f%%", rate*100)
		writeJSON(w, http.StatusOK, map[string]any{"fail_rate": rate})
	})

	// POST /admin/latency?ms=450 - demo knob for the cache scenario.
	mux.HandleFunc("POST /admin/latency", func(w http.ResponseWriter, r *http.Request) {
		ms, err := strconv.ParseInt(orDefault(r.URL.Query().Get("ms"), "450"), 10, 64)
		if err != nil || ms < 0 || ms > 10_000 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "ms must be between 0 and 10000"})
			return
		}
		s.latency.Store(ms)
		log.Printf("catalog: simulated db latency set to %dms", ms)
		writeJSON(w, http.StatusOK, map[string]any{"latency_ms": ms})
	})

	srv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	log.Printf("catalog: listening on %s (no metrics, no cache, no retries - that is the sidecar's job)", addr)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("catalog: server stopped: %v", err)
	}
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func orDefault(v, fallback string) string {
	if strings.TrimSpace(v) == "" {
		return fallback
	}
	return v
}
