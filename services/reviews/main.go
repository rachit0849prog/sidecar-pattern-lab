// Command reviews is the second core business service of the lab.
//
// Its only reason to exist is to prove that the sidecar is generic: the very
// same sidecar image, with a different environment configuration, enhances
// this service too. Like the catalog service it contains no caching, no
// metrics, no request IDs, no retries and no structured logging.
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
	"sync/atomic"
	"time"
)

// Review is a single customer review for a product.
type Review struct {
	Author string `json:"author"`
	Stars  int    `json:"stars"`
	Text   string `json:"text"`
}

var reviewsByProduct = map[string][]Review{
	"p-1001": {
		{Author: "mira", Stars: 5, Text: "Crisp switches, no flex in the case."},
		{Author: "tobias", Stars: 4, Text: "Great build, wish the cable were braided."},
	},
	"p-1002": {
		{Author: "yuki", Stars: 4, Text: "Colours are accurate out of the box."},
	},
	"p-1003": {
		{Author: "sam", Stars: 2, Text: "Gets warm under load, HDMI port died after a month."},
		{Author: "lena", Stars: 5, Text: "Exactly what my laptop needed."},
	},
	"p-1004": {
		{Author: "ravi", Stars: 5, Text: "ANC is excellent on the train."},
	},
	"p-1005": {
		{Author: "noor", Stars: 3, Text: "Fine in daylight, noisy in a dim room."},
	},
}

type service struct {
	queries  atomic.Int64
	failRate atomic.Uint64 // parts per million
	latency  atomic.Int64  // extra milliseconds per read
}

var errInjected = errors.New("injected upstream failure")

func (s *service) read() error {
	s.queries.Add(1)
	if d := s.latency.Load(); d > 0 {
		jitter := time.Duration(rand.Int63n(d/4+1)) * time.Millisecond
		time.Sleep(time.Duration(d)*time.Millisecond + jitter)
	}
	if r := s.failRate.Load(); r > 0 && uint64(rand.Int63n(1_000_000)) < r {
		return errInjected
	}
	return nil
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("reviews: encoding response failed: %v", err)
	}
}

func average(rs []Review) float64 {
	if len(rs) == 0 {
		return 0
	}
	sum := 0
	for _, r := range rs {
		sum += r.Stars
	}
	return float64(sum) / float64(len(rs))
}

func main() {
	addr := envOr("REVIEWS_ADDR", "127.0.0.1:8081")
	s := &service{}
	s.latency.Store(250)
	mux := http.NewServeMux()

	// GET /reviews/{productID} - reviews plus the average rating.
	mux.HandleFunc("GET /reviews/{productID}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("productID")
		if err := s.read(); err != nil {
			log.Printf("reviews: lookup %s failed: %v", id, err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		rs, ok := reviewsByProduct[id]
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "no reviews for product: " + id})
			return
		}
		log.Printf("reviews: served /reviews/%s (%d reviews, backend reads so far: %d)", id, len(rs), s.queries.Load())
		writeJSON(w, http.StatusOK, map[string]any{
			"product_id": id,
			"reviews":    rs,
			"average":    average(rs),
			"count":      len(rs),
		})
	})

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"status":        "ok",
			"service":       "reviews",
			"backend_reads": s.queries.Load(),
			"fail_rate":     float64(s.failRate.Load()) / 1_000_000,
			"latency_ms":    s.latency.Load(),
		})
	})

	mux.HandleFunc("POST /admin/fail", func(w http.ResponseWriter, r *http.Request) {
		rate, err := strconv.ParseFloat(orDefault(r.URL.Query().Get("rate"), "0"), 64)
		if err != nil || rate < 0 || rate > 1 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "rate must be between 0 and 1"})
			return
		}
		s.failRate.Store(uint64(rate * 1_000_000))
		log.Printf("reviews: failure injection set to %.0f%%", rate*100)
		writeJSON(w, http.StatusOK, map[string]any{"fail_rate": rate})
	})

	mux.HandleFunc("POST /admin/latency", func(w http.ResponseWriter, r *http.Request) {
		ms, err := strconv.ParseInt(orDefault(r.URL.Query().Get("ms"), "250"), 10, 64)
		if err != nil || ms < 0 || ms > 10_000 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "ms must be between 0 and 10000"})
			return
		}
		s.latency.Store(ms)
		log.Printf("reviews: simulated latency set to %dms", ms)
		writeJSON(w, http.StatusOK, map[string]any{"latency_ms": ms})
	})

	srv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	log.Printf("reviews: listening on %s", addr)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("reviews: server stopped: %v", err)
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
