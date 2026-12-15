// Command sidecar is a generic sidecar proxy.
//
// It is deployed next to an application container and shares its network
// namespace. The application binds to loopback only, so the sidecar is the
// only path in. Every cross-cutting concern lives here and nowhere in the
// application:
//
//   - response caching with TTL, request collapsing and stale-on-error
//   - Prometheus metrics on /metrics
//   - structured JSON access logs with a propagated correlation id
//   - retries with exponential backoff and jitter
//   - a circuit breaker that stops hammering a failing application
//
// The same image runs in front of the catalog and the reviews service; only
// the environment differs. See compose.yaml and the README.
package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

// version is stamped into sidecar_build_info and the health endpoint.
const version = "1.0.0"

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	cfg, err := LoadConfig()
	if err != nil {
		logger.Error("invalid configuration", slog.String("error", err.Error()))
		os.Exit(1)
	}
	logger = logger.With(slog.String("service", cfg.ServiceName), slog.String("component", "sidecar"))

	registry := NewRegistry()
	registry.SetGauge("sidecar_build_info", 1,
		"service", cfg.ServiceName, "version", version, "upstream", cfg.UpstreamURL)

	proxy := NewProxy(cfg, registry, logger)

	mux := http.NewServeMux()

	// The sidecar's own endpoints. They are namespaced so they cannot clash
	// with the application's routes, which are proxied unchanged.
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		if err := registry.Render(w); err != nil {
			logger.Error("writing metrics failed", slog.String("error", err.Error()))
		}
	})

	mux.HandleFunc("GET /sidecar/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, logger, http.StatusOK, map[string]any{
			"status":        "ok",
			"service":       cfg.ServiceName,
			"version":       version,
			"upstream":      cfg.UpstreamURL,
			"breaker_state": proxy.Breaker().State().String(),
			"cache_entries": proxy.Cache().Len(),
			"cache_ttl":     cfg.CacheTTL.String(),
		})
	})

	// Purging the cache by hand makes the caching demo repeatable without a
	// restart of the whole stack.
	mux.HandleFunc("POST /sidecar/cache/purge", func(w http.ResponseWriter, r *http.Request) {
		removed := proxy.Cache().Purge()
		registry.SetGauge("sidecar_cache_entries", 0, "service", cfg.ServiceName)
		logger.Info("cache purged", slog.Int("removed", removed))
		writeJSON(w, logger, http.StatusOK, map[string]any{"purged": removed})
	})

	// Everything else belongs to the application.
	mux.Handle("/", proxy)

	srv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	// Graceful shutdown: Compose sends SIGTERM on `docker compose down`, and
	// in-flight requests should still be finished.
	idleClosed := make(chan struct{})
	go func() {
		stop := make(chan os.Signal, 1)
		signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
		sig := <-stop
		logger.Info("shutdown signal received", slog.String("signal", sig.String()))
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			logger.Error("graceful shutdown failed", slog.String("error", err.Error()))
		}
		close(idleClosed)
	}()

	logger.Info("sidecar starting", slog.String("config", cfg.Summary()))
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		logger.Error("server stopped", slog.String("error", err.Error()))
		os.Exit(1)
	}
	<-idleClosed
	logger.Info("sidecar stopped")
}

func writeJSON(w http.ResponseWriter, logger *slog.Logger, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		logger.Error("encoding response failed", slog.String("error", err.Error()))
	}
}
