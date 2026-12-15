package main

import (
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// This file is a very small Prometheus exposition implementation.
//
// The lab deliberately avoids third-party client libraries: writing the text
// format by hand is about thirty lines and makes it obvious what a scrape
// endpoint actually is. The format is documented at
// https://prometheus.io/docs/instrumenting/exposition_formats/
//
// Everything here is safe for concurrent use: the sidecar records metrics from
// every request goroutine while Prometheus scrapes.

type metricType string

const (
	typeCounter   metricType = "counter"
	typeGauge     metricType = "gauge"
	typeHistogram metricType = "histogram"
)

// defaultBuckets covers "fast cache hit" (5ms) up to "slow upstream" (10s),
// which is the range this system actually produces.
var defaultBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}

type histogram struct {
	counts []uint64 // per bucket, non-cumulative; made cumulative when rendered
	sum    float64
	total  uint64
}

type family struct {
	name    string
	help    string
	typ     metricType
	values  map[string]float64    // label set -> value (counter, gauge)
	hists   map[string]*histogram // label set -> histogram
	buckets []float64
}

// Registry holds every metric family the sidecar exposes.
type Registry struct {
	mu       sync.Mutex
	families map[string]*family
}

// NewRegistry builds a registry with all of the sidecar's metrics declared up
// front, so /metrics lists them even before the first request arrives.
func NewRegistry() *Registry {
	r := &Registry{families: map[string]*family{}}
	r.register("sidecar_build_info", "Build and configuration info of this sidecar instance.", typeGauge, nil)
	r.register("sidecar_requests_total", "Requests handled by the sidecar, by route and response code.", typeCounter, nil)
	r.register("sidecar_request_duration_seconds", "End-to-end request duration as observed by the sidecar.", typeHistogram, defaultBuckets)
	r.register("sidecar_cache_events_total", "Cache outcomes: hit, miss, stale, bypass or store.", typeCounter, nil)
	r.register("sidecar_cache_entries", "Number of entries currently held in the sidecar response cache.", typeGauge, nil)
	r.register("sidecar_upstream_requests_total", "Requests forwarded to the local upstream application, by outcome.", typeCounter, nil)
	r.register("sidecar_upstream_duration_seconds", "Duration of a single upstream attempt.", typeHistogram, defaultBuckets)
	r.register("sidecar_upstream_retries_total", "Retry attempts made against the upstream application.", typeCounter, nil)
	r.register("sidecar_breaker_state", "Circuit breaker state: 0 closed, 1 half-open, 2 open.", typeGauge, nil)
	r.register("sidecar_breaker_transitions_total", "Circuit breaker state transitions.", typeCounter, nil)
	r.register("sidecar_breaker_short_circuits_total", "Requests rejected because the circuit breaker was open.", typeCounter, nil)
	return r
}

func (r *Registry) register(name, help string, typ metricType, buckets []float64) {
	r.families[name] = &family{
		name:    name,
		help:    help,
		typ:     typ,
		values:  map[string]float64{},
		hists:   map[string]*histogram{},
		buckets: buckets,
	}
}

// Add increments a counter by delta. Labels are given as key, value pairs.
func (r *Registry) Add(name string, delta float64, labelPairs ...string) {
	key := renderLabels(labelPairs...)
	r.mu.Lock()
	defer r.mu.Unlock()
	if f, ok := r.families[name]; ok {
		f.values[key] += delta
	}
}

// Inc increments a counter by one.
func (r *Registry) Inc(name string, labelPairs ...string) {
	r.Add(name, 1, labelPairs...)
}

// SetGauge overwrites a gauge value.
func (r *Registry) SetGauge(name string, v float64, labelPairs ...string) {
	key := renderLabels(labelPairs...)
	r.mu.Lock()
	defer r.mu.Unlock()
	if f, ok := r.families[name]; ok {
		f.values[key] = v
	}
}

// Observe records one sample in a histogram.
func (r *Registry) Observe(name string, v float64, labelPairs ...string) {
	key := renderLabels(labelPairs...)
	r.mu.Lock()
	defer r.mu.Unlock()
	f, ok := r.families[name]
	if !ok || f.typ != typeHistogram {
		return
	}
	h, ok := f.hists[key]
	if !ok {
		h = &histogram{counts: make([]uint64, len(f.buckets))}
		f.hists[key] = h
	}
	h.sum += v
	h.total++
	for i, b := range f.buckets {
		if v <= b {
			h.counts[i]++
			break // non-cumulative; made cumulative at render time
		}
	}
}

// Render writes the whole registry in the Prometheus text exposition format.
func (r *Registry) Render(w io.Writer) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	names := make([]string, 0, len(r.families))
	for name := range r.families {
		names = append(names, name)
	}
	sort.Strings(names)

	var b strings.Builder
	for _, name := range names {
		f := r.families[name]
		if len(f.values) == 0 && len(f.hists) == 0 {
			continue // nothing recorded yet, skip the family entirely
		}
		fmt.Fprintf(&b, "# HELP %s %s\n", f.name, f.help)
		fmt.Fprintf(&b, "# TYPE %s %s\n", f.name, f.typ)

		if f.typ == typeHistogram {
			for _, key := range sortedKeys(f.hists) {
				h := f.hists[key]
				cumulative := uint64(0)
				for i, bound := range f.buckets {
					cumulative += h.counts[i]
					fmt.Fprintf(&b, "%s_bucket%s %d\n", f.name,
						withLabel(key, "le", formatFloat(bound)), cumulative)
				}
				fmt.Fprintf(&b, "%s_bucket%s %d\n", f.name, withLabel(key, "le", "+Inf"), h.total)
				fmt.Fprintf(&b, "%s_sum%s %s\n", f.name, braces(key), formatFloat(h.sum))
				fmt.Fprintf(&b, "%s_count%s %d\n", f.name, braces(key), h.total)
			}
			continue
		}

		for _, key := range sortedKeys(f.values) {
			fmt.Fprintf(&b, "%s%s %s\n", f.name, braces(key), formatFloat(f.values[key]))
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// renderLabels turns key/value pairs into a deterministic, escaped label set
// such as `route="/products",service="catalog"` (without the braces).
func renderLabels(labelPairs ...string) string {
	if len(labelPairs) < 2 {
		return ""
	}
	type kv struct{ k, v string }
	pairs := make([]kv, 0, len(labelPairs)/2)
	for i := 0; i+1 < len(labelPairs); i += 2 {
		pairs = append(pairs, kv{labelPairs[i], labelPairs[i+1]})
	}
	sort.Slice(pairs, func(i, j int) bool { return pairs[i].k < pairs[j].k })

	var b strings.Builder
	for i, p := range pairs {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(p.k)
		b.WriteString(`="`)
		b.WriteString(escapeLabelValue(p.v))
		b.WriteByte('"')
	}
	return b.String()
}

func escapeLabelValue(v string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(v)
}

func braces(labelSet string) string {
	if labelSet == "" {
		return ""
	}
	return "{" + labelSet + "}"
}

func withLabel(labelSet, key, value string) string {
	extra := key + `="` + escapeLabelValue(value) + `"`
	if labelSet == "" {
		return "{" + extra + "}"
	}
	return "{" + labelSet + "," + extra + "}"
}

func formatFloat(f float64) string {
	return strconv.FormatFloat(f, 'g', -1, 64)
}
