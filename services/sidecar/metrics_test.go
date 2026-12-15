package main

import (
	"io"
	"log/slog"
	"strings"
	"testing"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewJSONHandler(io.Discard, nil))
}

func render(t *testing.T, r *Registry) string {
	t.Helper()
	var sb strings.Builder
	if err := r.Render(&sb); err != nil {
		t.Fatalf("Render returned an error: %v", err)
	}
	return sb.String()
}

func TestRegistryRendersCounterWithSortedLabels(t *testing.T) {
	r := NewRegistry()
	r.Inc("sidecar_requests_total", "service", "catalog", "code", "200", "route", "/products")
	r.Inc("sidecar_requests_total", "service", "catalog", "code", "200", "route", "/products")

	out := render(t, r)
	want := `sidecar_requests_total{code="200",route="/products",service="catalog"} 2`
	if !strings.Contains(out, want) {
		t.Fatalf("exposition missing %q\ngot:\n%s", want, out)
	}
	if !strings.Contains(out, "# TYPE sidecar_requests_total counter") {
		t.Fatalf("exposition missing TYPE line\ngot:\n%s", out)
	}
}

func TestRegistryRendersCumulativeHistogram(t *testing.T) {
	r := NewRegistry()
	for _, v := range []float64{0.004, 0.02, 0.3, 7} {
		r.Observe("sidecar_request_duration_seconds", v, "service", "catalog", "route", "/products")
	}

	out := render(t, r)
	labels := `{route="/products",service="catalog",`
	checks := map[string]string{
		"first bucket":   `sidecar_request_duration_seconds_bucket` + labels + `le="0.005"} 1`,
		"0.025 bucket":   `sidecar_request_duration_seconds_bucket` + labels + `le="0.025"} 2`,
		"0.5 bucket":     `sidecar_request_duration_seconds_bucket` + labels + `le="0.5"} 3`,
		"infinity":       `sidecar_request_duration_seconds_bucket` + labels + `le="+Inf"} 4`,
		"count":          `sidecar_request_duration_seconds_count{route="/products",service="catalog"} 4`,
		"histogram type": "# TYPE sidecar_request_duration_seconds histogram",
	}
	for name, want := range checks {
		if !strings.Contains(out, want) {
			t.Fatalf("%s: exposition missing %q\ngot:\n%s", name, want, out)
		}
	}
}

func TestRegistrySkipsEmptyFamilies(t *testing.T) {
	r := NewRegistry()
	r.Inc("sidecar_requests_total", "service", "catalog", "code", "200", "route", "/")

	out := render(t, r)
	if strings.Contains(out, "sidecar_breaker_transitions_total") {
		t.Fatalf("families without samples must be skipped\ngot:\n%s", out)
	}
}

func TestRegistryGaugeOverwrites(t *testing.T) {
	r := NewRegistry()
	r.SetGauge("sidecar_cache_entries", 5, "service", "catalog")
	r.SetGauge("sidecar_cache_entries", 2, "service", "catalog")

	out := render(t, r)
	if !strings.Contains(out, `sidecar_cache_entries{service="catalog"} 2`) {
		t.Fatalf("gauge should hold the latest value\ngot:\n%s", out)
	}
}

func TestEscapeLabelValue(t *testing.T) {
	got := renderLabels("route", `/a"b\c`)
	want := `route="/a\"b\\c"`
	if got != want {
		t.Fatalf("renderLabels = %q, want %q", got, want)
	}
}

func TestNormalizeRoute(t *testing.T) {
	cases := map[string]string{
		"/products":          "/products",
		"/products/p-1001":   "/products/{id}",
		"/products/p-1002":   "/products/{id}",
		"/reviews/p-1003":    "/reviews/{id}",
		"/healthz":           "/healthz",
		"/":                  "/",
		"/orders/42/items/7": "/orders/{id}/items/{id}",
	}
	for in, want := range cases {
		if got := normalizeRoute(in); got != want {
			t.Fatalf("normalizeRoute(%q) = %q, want %q", in, got, want)
		}
	}
}

// A freshly started sidecar must already expose the counters the dashboard
// queries, otherwise Grafana shows "No data" until the first failure occurs.
func TestNewProxyInitialisesDashboardSeries(t *testing.T) {
	reg := NewRegistry()
	NewProxy(Config{ServiceName: "catalog", UpstreamURL: "http://127.0.0.1:1"}, reg, discardLogger())

	for _, want := range []string{
		`sidecar_breaker_state{service="catalog"} 0`,
		`sidecar_cache_entries{service="catalog"} 0`,
		`sidecar_upstream_retries_total{service="catalog"} 0`,
		`sidecar_breaker_short_circuits_total{service="catalog"} 0`,
	} {
		if !strings.Contains(render(t, reg), want) {
			t.Fatalf("a new sidecar should already expose %q", want)
		}
	}
}
