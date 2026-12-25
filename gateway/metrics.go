package main

import (
	"bytes"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

var buckets = []float64{0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10} // seconds

type histogram struct {
	counts []int64 // one per bucket, plus one for everything slower
	sum    float64
}

// metrics counts requests. Its labels come from our own route table, never from the client: a label
// that a stranger can choose lets them fill our memory with new ones.
// shortcut: a copy that the registry has removed keeps its few lines until a restart. Drop them if copies often move
type metrics struct {
	mu        sync.Mutex
	counts    map[string]int64 // by name and labels
	durations map[string]*histogram
}

func newMetrics() *metrics {
	return &metrics{counts: map[string]int64{}, durations: map[string]*histogram{}}
}

func (m *metrics) observe(route, method string, status int, took time.Duration) {
	switch method {
	case "GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS":
	default:
		method = "other"
	}
	i, _ := slices.BinarySearch(buckets, took.Seconds())

	m.mu.Lock()
	defer m.mu.Unlock()
	m.counts[fmt.Sprintf(`http_requests_total{route=%q,method=%q,status="%d"}`, route, method, status)]++
	label := fmt.Sprintf(`route=%q`, route)
	h := m.durations[label]
	if h == nil {
		h = &histogram{counts: make([]int64, len(buckets)+1)}
		m.durations[label] = h
	}
	h.counts[i]++
	h.sum += took.Seconds()
}

// count adds one to a counter, such as `gateway_retries_total{result="sent"}`.
func (m *metrics) count(nameAndLabels string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.counts[nameAndLabels]++
}

// get adds up the counters that begin like this. It's for the tests.
func (m *metrics) get(prefix string) (n int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for name, value := range m.counts {
		if strings.HasPrefix(name, prefix) {
			n += value
		}
	}
	return n
}

func (g *gateway) serveMetrics(w http.ResponseWriter, r *http.Request) {
	var b bytes.Buffer
	m := g.metrics
	m.mu.Lock()
	last := ""
	for _, name := range slices.Sorted(maps.Keys(m.counts)) {
		if family, _, _ := strings.Cut(name, "{"); family != last {
			fmt.Fprintf(&b, "# TYPE %s counter\n", family)
			last = family
		}
		fmt.Fprintf(&b, "%s %d\n", name, m.counts[name])
	}
	b.WriteString("# TYPE http_request_duration_seconds histogram\n")
	for _, label := range slices.Sorted(maps.Keys(m.durations)) {
		h := m.durations[label]
		var total int64
		for i, n := range h.counts {
			total += n // each bucket also counts everything faster than itself
			le := "+Inf"
			if i < len(buckets) {
				le = fmt.Sprint(buckets[i])
			}
			fmt.Fprintf(&b, "http_request_duration_seconds_bucket{%s,le=%q} %d\n", label, le, total)
		}
		fmt.Fprintf(&b, "http_request_duration_seconds_sum{%s} %g\n", label, h.sum)
		fmt.Fprintf(&b, "http_request_duration_seconds_count{%s} %d\n", label, total)
	}
	m.mu.Unlock()

	var states, busy strings.Builder
	for _, rt := range g.routes {
		for _, s := range rt.pool.states() {
			fmt.Fprintf(&states, "gateway_copy_state{copy=%q,state=%q} 1\n", s.URL, s.State)
			fmt.Fprintf(&busy, "gateway_copy_in_flight{copy=%q} %d\n", s.URL, s.InFlight)
		}
	}
	fmt.Fprintf(&b, "# TYPE gateway_copy_state gauge\n%s# TYPE gateway_copy_in_flight gauge\n%s", &states, &busy)
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	w.Write(b.Bytes())
}
