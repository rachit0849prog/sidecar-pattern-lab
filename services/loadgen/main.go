// Command loadgen sends a steady trickle of requests at the sidecars so the
// Grafana dashboard has something to show without anybody clicking curl in a
// loop. It is a demo aid, not part of the pattern being demonstrated.
package main

import (
	"context"
	"io"
	"log"
	"math/rand"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

func main() {
	targets := envList("TARGETS", "http://catalog:8080/products,http://catalog:8080/products/p-1001,http://reviews:8080/reviews/p-1001")
	rps := envFloat("REQUESTS_PER_SECOND", 4)
	warmup := envDuration("WARMUP", 5*time.Second)

	if len(targets) == 0 {
		log.Fatal("loadgen: TARGETS is empty, nothing to do")
	}

	log.Printf("loadgen: waiting %s for the services to come up", warmup)
	time.Sleep(warmup)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	client := &http.Client{Timeout: 10 * time.Second}
	interval := time.Duration(float64(time.Second) / rps)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	log.Printf("loadgen: sending ~%.1f req/s across %d targets", rps, len(targets))

	var wg sync.WaitGroup
	var mu sync.Mutex
	stats := map[string]int{}
	report := time.NewTicker(15 * time.Second)
	defer report.Stop()

	for {
		select {
		case <-ctx.Done():
			wg.Wait()
			log.Print("loadgen: stopped")
			return

		case <-report.C:
			mu.Lock()
			log.Printf("loadgen: results so far: %v", stats)
			mu.Unlock()

		case <-ticker.C:
			target := targets[rand.Intn(len(targets))]
			wg.Add(1)
			go func(url string) {
				defer wg.Done()
				outcome := fetch(ctx, client, url)
				mu.Lock()
				stats[outcome]++
				mu.Unlock()
			}(target)
		}
	}
}

// fetch performs one request and reports a coarse outcome label such as
// "200 HIT" so the container log doubles as a crude cache monitor.
func fetch(ctx context.Context, client *http.Client, url string) string {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "request_error"
	}
	resp, err := client.Do(req)
	if err != nil {
		return "transport_error"
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)

	cache := resp.Header.Get("X-Cache")
	if cache == "" {
		cache = "NONE"
	}
	return strconv.Itoa(resp.StatusCode) + " " + cache
}

func envList(key, fallback string) []string {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		raw = fallback
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func envFloat(key string, fallback float64) float64 {
	if v, err := strconv.ParseFloat(strings.TrimSpace(os.Getenv(key)), 64); err == nil && v > 0 {
		return v
	}
	return fallback
}

func envDuration(key string, fallback time.Duration) time.Duration {
	if v, err := time.ParseDuration(strings.TrimSpace(os.Getenv(key))); err == nil {
		return v
	}
	return fallback
}
