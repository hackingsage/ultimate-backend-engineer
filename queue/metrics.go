package main

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

// ANCHOR: metrics
var buckets = []float64{0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10} // seconds

type histogram struct {
	counts []int64 // one per bucket, plus one for everything slower
	sum    float64
}

// metrics counts requests. Its labels come from our own route table, never from the client: a label
// that a stranger can choose lets them fill our memory with new ones.
type metrics struct {
	mu        sync.Mutex
	requests  map[string]int64 // by label text
	durations map[string]*histogram
}

func newMetrics() *metrics {
	return &metrics{requests: map[string]int64{}, durations: map[string]*histogram{}}
}

func (m *metrics) observe(pattern, method string, status int, took time.Duration) {
	route := pattern[strings.IndexByte(pattern, ' ')+1:] // "GET /healthz" -> "/healthz"
	if route == "" {
		route = "none" // the mux answered by itself, with a redirect
	}
	switch method {
	case "GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS":
	default:
		method = "other"
	}
	i, _ := slices.BinarySearch(buckets, took.Seconds())

	m.mu.Lock()
	defer m.mu.Unlock()
	m.requests[fmt.Sprintf(`route=%q,method=%q,status="%d"`, route, method, status)]++
	label := fmt.Sprintf(`route=%q`, route)
	h := m.durations[label]
	if h == nil {
		h = &histogram{counts: make([]int64, len(buckets)+1)}
		m.durations[label] = h
	}
	h.counts[i]++
	h.sum += took.Seconds()
}

// ANCHOR_END: metrics

func (a *App) serveMetrics(w http.ResponseWriter, r *http.Request) error {
	var b bytes.Buffer
	m := a.metrics
	m.mu.Lock()
	b.WriteString("# TYPE http_requests_total counter\n")
	for _, label := range slices.Sorted(maps.Keys(m.requests)) {
		fmt.Fprintf(&b, "http_requests_total{%s} %d\n", label, m.requests[label])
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
	a.queueMetrics(r.Context(), &b)

	pool := a.pool.Stat()
	b.WriteString("# TYPE db_pool_connections gauge\n")
	fmt.Fprintf(&b, "db_pool_connections{state=\"in_use\"} %d\n", pool.AcquiredConns())
	fmt.Fprintf(&b, "db_pool_connections{state=\"idle\"} %d\n", pool.IdleConns())
	fmt.Fprintf(&b, "db_pool_connections{state=\"max\"} %d\n", pool.MaxConns())

	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	_, err := w.Write(b.Bytes())
	return err
}

// ANCHOR: queue_metrics
// queueMetrics describes the waiting work. Every copy of the service reports the same numbers: don't add them up.
func (a *App) queueMetrics(ctx context.Context, b *bytes.Buffer) {
	type count struct {
		Queue, State string
		Jobs         int64
		Oldest       int64 // seconds since the oldest one could have started
	}
	rows, _ := a.pool.Query(ctx, `select queue, state, count(*),
			coalesce(extract(epoch from now() - min(run_at) filter (where run_at <= now())), 0)::bigint
		from jobs where state in ('ready', 'leased', 'dead') group by queue, state order by queue, state`)
	counts, err := pgx.CollectRows(rows, pgx.RowToStructByPos[count])
	if err != nil {
		a.log.Error("queue metrics", "error", err.Error()) // the other metrics matter most when the database is away
		return
	}
	b.WriteString("# TYPE queue_jobs gauge\n")
	for _, c := range counts {
		fmt.Fprintf(b, "queue_jobs{queue=%q,state=%q} %d\n", c.Queue, c.State, c.Jobs)
	}
	b.WriteString("# TYPE queue_oldest_ready_seconds gauge\n")
	for _, c := range counts {
		if c.State == "ready" {
			fmt.Fprintf(b, "queue_oldest_ready_seconds{queue=%q} %d\n", c.Queue, c.Oldest)
		}
	}
}

// ANCHOR_END: queue_metrics
