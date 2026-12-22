package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ANCHOR: limits
const (
	maxEvent    = 1 << 20 // key and value of one event
	maxBatch    = 4 << 20 // all of one request
	maxRead     = 4 << 20 // what one read may ask for
	maxWait     = 10 * time.Second
	maxWaiting  = 1000 // readers waiting for news at once; the next ones get an empty answer after a short pause
	maxConns    = 2000
	groupSilent = 10 * time.Second
)

// ANCHOR_END: limits

type broker struct {
	cfg     config
	topics  map[string][]*partition
	groups  *groups
	log     *slog.Logger
	waiting chan struct{} // one slot per waiting reader

	mu       sync.Mutex
	requests map[string]int64 // by route and status, both from our own lists
	appended map[string]int64 // by topic
	read     map[string]int64
	waits    atomic.Int64
}

func newBroker(c config, fs fsys, log *slog.Logger) (*broker, error) {
	b := &broker{cfg: c, topics: map[string][]*partition{}, log: log, waiting: make(chan struct{}, maxWaiting),
		requests: map[string]int64{}, appended: map[string]int64{}, read: map[string]int64{}}
	for _, t := range c.Topics {
		if err := samePartitions(fs, filepath.Join(c.DataDir, "topics", t.Name), t.Partitions); err != nil {
			b.close()
			return nil, err
		}
		for i := range t.Partitions {
			p, err := openPartition(fs, filepath.Join(c.DataDir, "topics", t.Name, strconv.Itoa(i)),
				retention{MaxAge: t.MaxAge.Duration, MaxBytes: t.MaxBytes, SegmentBytes: 64 << 20})
			if err != nil {
				b.close()
				return nil, fmt.Errorf("topic %s, partition %d: %w", t.Name, i, err)
			}
			// ANCHOR: cut_log
			if p.cut > 0 { // the end of a write that a crash interrupted, and that nobody was told about
				log.Warn("cut off an unfinished end", "topic", t.Name, "partition", i, "bytes", p.cut)
			}
			// ANCHOR_END: cut_log
			b.topics[t.Name] = append(b.topics[t.Name], p)
		}
	}
	g, err := openGroups(fs, filepath.Join(c.DataDir, "groups"), groupSilent)
	if err != nil {
		b.close()
		return nil, err
	}
	b.groups = g
	return b, nil
}

// samePartitions refuses a topic whose number of partitions isn't what's on disk. With another number, a key would go to another
// partition, and its events would no longer be in order.
func samePartitions(fs fsys, dir string, want int) error {
	names, _ := fs.ReadDir(dir) // a topic that doesn't exist yet has no folder
	have := 0
	for _, n := range names {
		if _, err := strconv.Atoi(n); err == nil {
			have++
		}
	}
	if have > 0 && have != want {
		return fmt.Errorf("topic %s has %d partitions on disk, and the configuration says %d. The number can't change: keys would "+
			"go to other partitions, out of order. Make a new topic instead", filepath.Base(dir), have, want)
	}
	return nil
}

func (b *broker) close() {
	for _, ps := range b.topics {
		for _, p := range ps {
			p.close()
		}
	}
}

// forgetLoop deletes old segments once a minute.
func (b *broker) forgetLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Minute):
		}
		for name, ps := range b.topics {
			for i, p := range ps {
				if n := p.forget(time.Now()); n > 0 {
					b.log.Info("forgot old segments", "topic", name, "partition", i, "segments", n)
				}
			}
		}
	}
}

// ANCHOR: routes
func (b *broker) handler() http.Handler {
	mux := http.NewServeMux()
	route := func(pattern, role string, h func(w http.ResponseWriter, r *http.Request) error) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			rec := &statusWriter{ResponseWriter: w, status: http.StatusOK}
			err := b.allowed(r, role)
			if err == nil {
				err = h(rec, r)
			}
			if err != nil {
				b.answerError(rec, err)
			}
			b.mu.Lock()
			b.requests[fmt.Sprintf(`route=%q,status="%d"`, pattern, rec.status)]++
			b.mu.Unlock()
		})
	}
	route("POST /topics/{topic}/events", "write", b.produce)
	route("GET /topics/{topic}/partitions/{partition}/events", "read", b.fetch)
	route("GET /topics/{topic}/partitions/{partition}", "read", b.partitionInfo)
	route("POST /groups/{group}/join", "read", b.join)
	route("POST /groups/{group}/heartbeat", "read", b.heartbeat)
	route("POST /groups/{group}/leave", "read", b.leave)
	route("POST /groups/{group}/commit", "read", b.commit)
	route("GET /groups/{group}/progress", "read", b.progress)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { fmt.Fprintln(w, "ok") })
	mux.HandleFunc("GET /metrics", b.metrics)
	return mux
}

// ANCHOR_END: routes

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (s *statusWriter) WriteHeader(status int) {
	s.status = status
	s.ResponseWriter.WriteHeader(status)
}

type apiError struct {
	Status int    `json:"-"`
	Code   string `json:"code"`
	Detail string `json:"detail"`
	Oldest *int64 `json:"oldest,omitempty"`
	Next   *int64 `json:"next,omitempty"`
}

func (e *apiError) Error() string { return e.Code + ": " + e.Detail }

func fail(status int, code, detail string) error {
	return &apiError{Status: status, Code: code, Detail: detail}
}

func (b *broker) answerError(w http.ResponseWriter, err error) {
	var e *apiError
	var gone goneError
	switch {
	case errors.As(err, &e):
	case errors.As(err, &gone):
		e = &apiError{Status: http.StatusGone, Code: "gone", Detail: "that offset was deleted", Oldest: &gone.Oldest}
	case errors.Is(err, errRejoin):
		e = &apiError{Status: http.StatusConflict, Code: "rejoin", Detail: "the group changed; join again"}
	case errors.Is(err, errNotOwner), errors.Is(err, errTopics):
		e = &apiError{Status: http.StatusConflict, Code: "refused", Detail: err.Error()}
	case errors.Is(err, errInvalid):
		e = &apiError{Status: http.StatusUnprocessableEntity, Code: "invalid", Detail: err.Error()}
	default:
		b.log.Error("request failed", "error", err.Error())
		e = &apiError{Status: http.StatusServiceUnavailable, Code: "unavailable", Detail: "try again"}
	}
	writeJSON(w, e.Status, e)
}

func writeJSON(w http.ResponseWriter, status int, v any) error {
	body, err := json.Marshal(v)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, err = w.Write(append(body, '\n'))
	return err
}

// ANCHOR: allowed

// allowed checks the password for a role. The write password may also read. Without passwords, the broker listens on this machine only.
func (b *broker) allowed(r *http.Request, role string) error {
	want := map[string][]string{"write": {b.cfg.WritePassword}, "read": {b.cfg.ReadPassword, b.cfg.WritePassword}}[role]
	if want[0] == "" {
		return nil
	}
	got, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	for _, w := range want {
		if w != "" && subtle.ConstantTimeCompare([]byte(got), []byte(w)) == 1 {
			return nil
		}
	}
	return fail(http.StatusUnauthorized, "unauthorized", "a "+role+" password is needed")
}

// ANCHOR_END: allowed

func (b *broker) topic(r *http.Request) ([]*partition, error) {
	ps, ok := b.topics[r.PathValue("topic")]
	if !ok {
		return nil, fail(http.StatusNotFound, "no_topic", "there is no such topic")
	}
	return ps, nil
}

func (b *broker) partition(r *http.Request) (*partition, string, error) {
	ps, err := b.topic(r)
	if err != nil {
		return nil, "", err
	}
	i, err := strconv.Atoi(r.PathValue("partition"))
	if err != nil || i < 0 || i >= len(ps) {
		return nil, "", fail(http.StatusNotFound, "no_partition", "there is no such partition")
	}
	return ps[i], r.PathValue("topic"), nil
}

// decode reads a JSON body of at most limit bytes.
func decode(w http.ResponseWriter, r *http.Request, limit int64, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		if errors.As(err, new(*http.MaxBytesError)) {
			return fail(http.StatusRequestEntityTooLarge, "too_large", fmt.Sprintf("a request may have at most %d bytes", limit))
		}
		return fail(http.StatusBadRequest, "bad_json", err.Error())
	}
	return nil
}

// ANCHOR: produce
type event struct {
	Key   string          `json:"key"`
	Value json.RawMessage `json:"value"` // any JSON, stored as it came
}

type placed struct {
	Partition int   `json:"partition"`
	Offset    int64 `json:"offset"`
}

// ANCHOR: produce_handler
// produce stores a batch, and answers only once all of it is on disk.
func (b *broker) produce(w http.ResponseWriter, r *http.Request) error {
	ps, err := b.topic(r)
	if err != nil {
		return err
	}
	var req struct{ Events []event }
	if err := decode(w, r, maxBatch+64<<10, &req); err != nil { // a little more, for the JSON around the events
		return err
	}
	if len(req.Events) == 0 {
		return fail(http.StatusUnprocessableEntity, "no_events", "send at least one event")
	}
	batches := make([][]record, len(ps)) // per partition, in the order of the request
	where := make([]placed, len(req.Events))
	total := 0
	for i, e := range req.Events {
		if len(e.Value) == 0 { // an empty value isn't JSON, and every later read of the partition would fail on it
			return fail(http.StatusUnprocessableEntity, "no_value", "every event needs a value, any JSON")
		}
		size := len(e.Key) + len(e.Value)
		if total += size; size > maxEvent || total > maxBatch {
			return fail(http.StatusRequestEntityTooLarge, "too_large", "an event may have 1 MiB, a request 4 MiB")
		}
		p := partitionOf(e.Key, len(ps))
		where[i] = placed{Partition: p, Offset: int64(len(batches[p]))} // position within its batch, for now
		batches[p] = append(batches[p], record{Key: []byte(e.Key), Value: e.Value})
	}

	// The partitions sync at the same time, each once for this whole batch and whatever else is waiting.
	firsts := make([]int64, len(ps))
	errs := make([]error, len(ps))
	var wg sync.WaitGroup
	for p, batch := range batches {
		if len(batch) > 0 {
			wg.Go(func() { firsts[p], errs[p] = ps[p].append(r.Context(), batch) })
		}
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return err // some may be stored anyway: the producer sends again, and readers see a duplicate
	}
	for i := range where {
		where[i].Offset += firsts[where[i].Partition]
	}
	b.mu.Lock()
	b.appended[r.PathValue("topic")] += int64(len(req.Events))
	b.mu.Unlock()
	return writeJSON(w, http.StatusOK, map[string]any{"events": where})
}

// ANCHOR_END: produce_handler

// ANCHOR: partition_of
// partitionOf: the same key always goes to the same partition, which keeps its events in order.
func partitionOf(key string, partitions int) int {
	h := fnv.New32a()
	h.Write([]byte(key))
	return int(h.Sum32() % uint32(partitions))
}

// ANCHOR_END: partition_of

// ANCHOR_END: produce

// ANCHOR: fetch
type stored struct {
	Offset int64           `json:"offset"`
	Time   time.Time       `json:"time"`
	Key    string          `json:"key"`
	Value  json.RawMessage `json:"value"`
}

// fetch answers with events from an offset on. If there are none yet, it waits for up to wait_ms.
func (b *broker) fetch(w http.ResponseWriter, r *http.Request) error {
	p, topic, err := b.partition(r)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	offset, err := strconv.ParseInt(q.Get("offset"), 10, 64)
	if err != nil || offset < 0 {
		return fail(http.StatusUnprocessableEntity, "bad_offset", "offset must be a whole number from 0")
	}
	maxBytes, wait := 1<<20, time.Duration(0)
	if s := q.Get("max_bytes"); s != "" {
		if maxBytes, err = strconv.Atoi(s); err != nil || maxBytes < 1 || maxBytes > maxRead {
			return fail(http.StatusUnprocessableEntity, "bad_max_bytes", "max_bytes must be from 1 to 4194304")
		}
	}
	if s := q.Get("wait_ms"); s != "" {
		ms, err := strconv.Atoi(s)
		if err != nil || ms < 0 || ms > int(maxWait/time.Millisecond) {
			return fail(http.StatusUnprocessableEntity, "bad_wait", "wait_ms must be from 0 to 10000")
		}
		wait = time.Duration(ms) * time.Millisecond
	}
	// ANCHOR: fetch_wait
	if next := p.next(); offset > next {
		e := &apiError{Status: http.StatusUnprocessableEntity, Code: "beyond_end", Detail: "nothing is at that offset yet; next says where the end is", Next: &next}
		return e
	}

	records, err := p.read(offset, maxBytes)
	if err == nil && len(records) == 0 && wait > 0 {
		select {
		case b.waiting <- struct{}{}:
			b.waits.Add(1)
			ctx, stop := context.WithTimeout(r.Context(), wait) // a reader that hangs up ends this too
			if p.wait(ctx, offset) {
				records, err = p.read(offset, maxBytes)
			}
			stop()
			b.waits.Add(-1)
			<-b.waiting
		default: // too many wait already. Answer empty, but not at once, or the reader would be back at once, again and again
			select {
			case <-r.Context().Done():
			case <-time.After(min(wait, 200*time.Millisecond)):
			}
		}
	}
	// ANCHOR_END: fetch_wait
	if err != nil {
		return err
	}
	out, next := make([]stored, len(records)), offset
	for i, rec := range records {
		out[i] = stored{Offset: rec.Offset, Time: rec.Time, Key: string(rec.Key), Value: rec.Value}
		next = rec.Offset + 1
	}
	b.mu.Lock()
	b.read[topic] += int64(len(out))
	b.mu.Unlock()
	return writeJSON(w, http.StatusOK, map[string]any{"events": out, "next": next})
}

// ANCHOR_END: fetch

func (b *broker) partitionInfo(w http.ResponseWriter, r *http.Request) error {
	p, _, err := b.partition(r)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, map[string]int64{"oldest": p.oldest(), "next": p.next()})
}

// ANCHOR: group_routes
type membership struct {
	Member     string                   `json:"member"`
	Topics     []string                 `json:"topics,omitempty"`
	Generation int64                    `json:"generation"`
	Progress   map[string]map[int]int64 `json:"progress,omitempty"`
}

func (b *broker) join(w http.ResponseWriter, r *http.Request) error {
	var m membership
	if err := decode(w, r, 64<<10, &m); err != nil {
		return err
	}
	topics := map[string]int{}
	for _, t := range m.Topics {
		ps, ok := b.topics[t]
		if !ok {
			return fail(http.StatusNotFound, "no_topic", "there is no topic "+strconv.Quote(t))
		}
		topics[t] = len(ps)
	}
	if len(topics) == 0 {
		return fail(http.StatusUnprocessableEntity, "no_topics", "name at least one topic")
	}
	a, err := b.groups.join(r.PathValue("group"), m.Member, topics, time.Now())
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, a)
}

func (b *broker) heartbeat(w http.ResponseWriter, r *http.Request) error {
	var m membership
	if err := decode(w, r, 64<<10, &m); err != nil {
		return err
	}
	if err := b.groups.heartbeat(r.PathValue("group"), m.Member, m.Generation, time.Now()); err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (b *broker) leave(w http.ResponseWriter, r *http.Request) error {
	var m membership
	if err := decode(w, r, 64<<10, &m); err != nil {
		return err
	}
	if err := b.groups.leave(r.PathValue("group"), m.Member, time.Now()); err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// commit stores how far a member got. It's refused if the member's partitions were given to somebody else meanwhile.
func (b *broker) commit(w http.ResponseWriter, r *http.Request) error {
	var m membership
	if err := decode(w, r, 1<<20, &m); err != nil {
		return err
	}
	for t, offsets := range m.Progress {
		ps, ok := b.topics[t]
		if !ok {
			return fail(http.StatusNotFound, "no_topic", "there is no topic "+strconv.Quote(t))
		}
		for p, offset := range offsets {
			if p < 0 || p >= len(ps) || offset < 0 || offset > ps[p].next() {
				return fail(http.StatusUnprocessableEntity, "bad_progress", fmt.Sprintf("%s/%d: no such partition, or an offset that doesn't exist yet", t, p))
			}
		}
	}
	if err := b.groups.commit(r.PathValue("group"), m.Member, m.Generation, m.Progress); err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// ANCHOR_END: group_routes

func (b *broker) progress(w http.ResponseWriter, r *http.Request) error {
	return writeJSON(w, http.StatusOK, map[string]any{"progress": b.groups.progress(r.PathValue("group"))})
}

func (b *broker) metrics(w http.ResponseWriter, r *http.Request) {
	var out strings.Builder
	b.mu.Lock()
	write := func(name string, m map[string]int64, label string) {
		for _, k := range slices.Sorted(maps.Keys(m)) {
			if label != "" {
				fmt.Fprintf(&out, "%s{%s=%q} %d\n", name, label, k, m[k])
			} else {
				fmt.Fprintf(&out, "%s{%s} %d\n", name, k, m[k])
			}
		}
	}
	write("broker_requests_total", b.requests, "")
	write("broker_events_appended_total", b.appended, "topic")
	write("broker_events_read_total", b.read, "topic")
	b.mu.Unlock()
	fmt.Fprintf(&out, "broker_waiting_readers %d\n", b.waits.Load())
	for _, name := range slices.Sorted(maps.Keys(b.topics)) {
		for i, p := range b.topics[name] {
			fmt.Fprintf(&out, "broker_partition_next_offset{topic=%q,partition=\"%d\"} %d\n", name, i, p.next())
		}
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	fmt.Fprint(w, out.String())
}

// serve answers until ctx ends. A limit on connections, and timeouts, so that nobody can make us hold on to them.
//
// shortcut: anybody who can reach the port can open all maxConns connections, password or not, and keep them busy with
// /healthz. The broker belongs on a private network. If it can't be, limit connections per address in front of it.
func (b *broker) serve(ctx context.Context, ln net.Listener) error {
	srv := &http.Server{Handler: b.handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second,
		WriteTimeout: maxWait + 20*time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10}
	go b.forgetLoop(ctx)
	go func() {
		<-ctx.Done()
		shut, stop := context.WithTimeout(context.Background(), maxWait+time.Second)
		defer stop()
		srv.Shutdown(shut)
	}()
	err := srv.Serve(&limitListener{Listener: ln, slots: make(chan struct{}, maxConns)})
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	return err
}

// limitListener accepts a new connection only when one of the slots is free.
type limitListener struct {
	net.Listener
	slots chan struct{}
}

func (l *limitListener) Accept() (net.Conn, error) {
	l.slots <- struct{}{}
	c, err := l.Listener.Accept()
	if err != nil {
		<-l.slots
		return nil, err
	}
	return &slotConn{Conn: c, free: func() { <-l.slots }}, nil
}

type slotConn struct {
	net.Conn
	once sync.Once
	free func()
}

func (c *slotConn) Close() error {
	c.once.Do(c.free)
	return c.Conn.Close()
}
