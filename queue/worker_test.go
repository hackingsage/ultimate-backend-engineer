package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// workerQueue is a stand-in for `queue serve`: just enough to lease jobs from memory, and to misbehave when asked.
type workerQueue struct {
	url         string
	lease       time.Duration
	renewDelay  time.Duration // how long the answer to a renewal takes
	unreachable atomic.Bool   // hang up on every request

	mu           sync.Mutex
	waiting      []leasedJob
	until        map[string]time.Time // when each current lease ends, by token
	leased       int                  // how many leases were ever given out
	renewed      int
	tooMany      bool // a worker asked for more than its free slots
	slots        int
	reports      []workerReport
	dropReports  int // refuse this many reports, then behave
	reportsTried int
}

type workerReport struct {
	job, what string // what: complete or fail
	Error     string `json:"error"`
	ForGood   bool   `json:"for_good"`
}

func newWorkerQueue(t *testing.T, slots int, jobs ...leasedJob) *workerQueue {
	q := &workerQueue{lease: time.Second, slots: slots, waiting: jobs, until: map[string]time.Time{}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/leases", q.giveLeases)
	mux.HandleFunc("POST /v1/leases/{token}/renew", q.renew)
	mux.HandleFunc("POST /v1/leases/{token}/{what}", q.report)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if q.unreachable.Load() {
			panic(http.ErrAbortHandler)
		}
		if r.Header.Get("Authorization") != "Bearer "+testWorker {
			workerProblem(w, 401, "unauthorized")
			return
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	q.url = srv.URL
	return q
}

func workerProblem(w http.ResponseWriter, status int, code string) {
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(problem{Status: status, Code: code, Detail: "from the test"})
}

func (q *workerQueue) giveLeases(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Queue, Worker string
		Max           int
		WaitSeconds   int `json:"wait_seconds"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	q.mu.Lock()
	defer q.mu.Unlock()
	if req.Queue != "q" || req.Worker != "w1" || req.Max < 1 || req.Max > 100 || req.WaitSeconds > 20 {
		workerProblem(w, 422, "bad_lease_request")
		return
	}
	q.tooMany = q.tooMany || len(q.until)+req.Max > q.slots
	out := []lease{}
	for len(out) < req.Max && len(q.waiting) > 0 {
		j := q.waiting[0]
		q.waiting = q.waiting[1:]
		q.leased++
		q.until["token-"+j.ID] = time.Now().Add(q.lease)
		out = append(out, lease{Token: "token-" + j.ID, LeaseSeconds: int(q.lease.Seconds()), Job: j})
	}
	if len(out) == 0 {
		q.mu.Unlock()
		time.Sleep(10 * time.Millisecond) // a very short long poll
		q.mu.Lock()
	}
	writeJSON(w, 200, obj{"leases": out})
}

func (q *workerQueue) renew(w http.ResponseWriter, r *http.Request) {
	q.mu.Lock()
	token := r.PathValue("token")
	current := time.Now().Before(q.until[token])
	if current {
		q.until[token] = time.Now().Add(q.lease)
		q.renewed++
	}
	q.mu.Unlock()
	if !current {
		workerProblem(w, 409, "lease_lost")
		return
	}
	time.Sleep(q.renewDelay)
	writeJSON(w, 200, obj{"lease_seconds": int(q.lease.Seconds())})
}

func (q *workerQueue) report(w http.ResponseWriter, r *http.Request) {
	q.mu.Lock()
	defer q.mu.Unlock()
	token := r.PathValue("token")
	q.reportsTried++
	if q.reportsTried <= q.dropReports {
		if q.reportsTried%2 == 0 {
			panic(http.ErrAbortHandler)
		}
		workerProblem(w, 503, "unavailable")
		return
	}
	if !time.Now().Before(q.until[token]) {
		workerProblem(w, 409, "lease_lost")
		return
	}
	delete(q.until, token)
	rep := workerReport{job: strings.TrimPrefix(token, "token-"), what: r.PathValue("what")}
	raw, _ := io.ReadAll(r.Body)
	json.Unmarshal(raw, &rep)
	q.reports = append(q.reports, rep)
	writeJSON(w, 200, obj{})
}

// look runs f while nothing else can change the queue.
func (q *workerQueue) look(f func()) {
	q.mu.Lock()
	defer q.mu.Unlock()
	f()
}

func (q *workerQueue) waitForReports(t *testing.T, n int) []workerReport {
	t.Helper()
	var got []workerReport
	workerWait(t, fmt.Sprintf("%d reports", n), func() bool {
		q.look(func() { got = append([]workerReport{}, q.reports...) })
		return len(got) >= n
	})
	return got
}

func workerWait(t *testing.T, what string, done func() bool) {
	t.Helper()
	for start := time.Now(); !done(); time.Sleep(5 * time.Millisecond) {
		if time.Since(start) > 10*time.Second {
			t.Fatal("gave up waiting for " + what)
		}
	}
}

// workerStart runs a worker over q. stop tells it to stop; ended is closed when run has returned.
func workerStart(t *testing.T, q *workerQueue, handlers map[string]jobHandler) (stop func(), ended chan struct{}) {
	w := &worker{client: newClient(q.url, testWorker), queue: "q", name: "w1", slots: q.slots,
		handlers: handlers, log: slog.New(slog.NewTextHandler(t.Output(), nil))}
	ctx, stop := context.WithCancel(context.Background())
	ended = make(chan struct{})
	go func() {
		defer close(ended)
		if err := w.run(ctx); err != nil {
			t.Error(err)
		}
	}()
	t.Cleanup(func() { stop(); <-ended })
	return stop, ended
}

func TestWorkerRunsJobs(t *testing.T) {
	t.Parallel()
	var jobs []leasedJob
	for i := range 200 {
		jobs = append(jobs, leasedJob{ID: fmt.Sprint(i), Kind: "work", Attempt: 1})
	}
	q := newWorkerQueue(t, 8, jobs...)
	var running, most atomic.Int64
	workerStart(t, q, map[string]jobHandler{"work": func(context.Context, leasedJob) error {
		n := running.Add(1)
		defer running.Add(-1)
		for old := most.Load(); n > old && !most.CompareAndSwap(old, n); old = most.Load() {
		}
		time.Sleep(5 * time.Millisecond)
		return nil
	}})
	seen := map[string]bool{}
	for _, r := range q.waitForReports(t, 200) {
		if r.what != "complete" || seen[r.job] {
			t.Errorf("unexpected report %+v", r)
		}
		seen[r.job] = true
	}
	if most.Load() != 8 {
		t.Errorf("%d jobs ran at once, want 8", most.Load())
	}
	q.look(func() {
		if q.tooMany {
			t.Error("the worker asked for more jobs than it had free slots")
		}
	})
}

func TestWorkerRenews(t *testing.T) {
	t.Parallel()
	q := newWorkerQueue(t, 1, leasedJob{ID: "long", Kind: "work"})
	workerStart(t, q, map[string]jobHandler{"work": func(ctx context.Context, _ leasedJob) error {
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-time.After(2500 * time.Millisecond): // two and a half leases
			return nil
		}
	}})
	if r := q.waitForReports(t, 1)[0]; r.what != "complete" {
		t.Errorf("got %+v", r)
	}
	q.look(func() {
		if q.leased != 1 || q.renewed < 5 {
			t.Errorf("leased %d times, renewed %d times", q.leased, q.renewed)
		}
	})
}

// The queue vanishes right after a renewal, and even that renewal's answer was slow. Counting from the answer
// would let the handler run on after the queue has given the job to someone else.
func TestWorkerStopsWhenLeaseIsLost(t *testing.T) {
	t.Parallel()
	q := newWorkerQueue(t, 1, leasedJob{ID: "j", Kind: "work"})
	q.lease, q.renewDelay = 2*time.Second, 500*time.Millisecond
	type end struct {
		started, ended time.Time
	}
	ends := make(chan end, 1)
	workerStart(t, q, map[string]jobHandler{"work": func(ctx context.Context, _ leasedJob) error {
		e := end{started: time.Now()}
		workerWait(t, "a renewal", func() (yes bool) { q.look(func() { yes = q.renewed == 1 }); return yes })
		q.unreachable.Store(true)
		<-ctx.Done()
		e.ended = time.Now()
		ends <- e
		return ctx.Err()
	}})
	e := <-ends
	q.look(func() {
		if left := q.until["token-j"].Sub(e.ended); left <= 0 {
			t.Errorf("the handler was stopped %v after the lease had run out", -left)
		}
	})
	if ran := e.ended.Sub(e.started); ran < 2*time.Second {
		t.Errorf("stopped after %v: the renewal should have bought more time", ran)
	}
}

func TestWorkerStopsWhenToldLeaseIsLost(t *testing.T) {
	t.Parallel()
	q := newWorkerQueue(t, 1, leasedJob{ID: "j", Kind: "work"})
	q.lease = 3 * time.Second
	cause := make(chan error, 1)
	stop, ended := workerStart(t, q, map[string]jobHandler{"work": func(ctx context.Context, _ leasedJob) error {
		q.look(func() { delete(q.until, "token-j") }) // somebody else has the job now
		start := time.Now()
		<-ctx.Done()
		if took := time.Since(start); took > 2*time.Second {
			t.Errorf("noticed only after %v", took)
		}
		cause <- context.Cause(ctx)
		return nil // even a handler that thinks it succeeded must not be reported
	}})
	if err := <-cause; !errors.Is(err, errLeaseLost) {
		t.Errorf("the context ended because of: %v", err)
	}
	stop()
	<-ended
	q.look(func() {
		if q.reportsTried != 0 {
			t.Errorf("%d reports were sent for a lost lease", q.reportsTried)
		}
	})
}

func TestReportIsRetried(t *testing.T) {
	t.Parallel()
	q := newWorkerQueue(t, 2, leasedJob{ID: "good", Kind: "good"}, leasedJob{ID: "bad", Kind: "bad"})
	q.lease, q.dropReports = 2*time.Second, 4
	var runs atomic.Int64
	workerStart(t, q, map[string]jobHandler{
		"good": func(context.Context, leasedJob) error { runs.Add(1); return nil },
		"bad":  func(context.Context, leasedJob) error { runs.Add(1); return errors.New("no luck") },
	})
	what := map[string]string{}
	for _, r := range q.waitForReports(t, 2) {
		what[r.job] = r.what
	}
	if what["good"] != "complete" || what["bad"] != "fail" || runs.Load() != 2 {
		t.Errorf("%v after %d runs", what, runs.Load())
	}
}

func TestHandlerPanic(t *testing.T) {
	t.Parallel()
	q := newWorkerQueue(t, 2, leasedJob{ID: "calm", Kind: "calm"}, leasedJob{ID: "boom", Kind: "boom"}, leasedJob{ID: "later", Kind: "calm"})
	panicked := make(chan struct{})
	workerStart(t, q, map[string]jobHandler{
		"calm": func(context.Context, leasedJob) error { <-panicked; return nil },
		"boom": func(context.Context, leasedJob) error { defer close(panicked); panic("the sky is falling") },
	})
	for _, r := range q.waitForReports(t, 3) {
		if r.job != "boom" && r.what != "complete" {
			t.Errorf("another job suffered: %+v", r)
		}
		if r.job == "boom" && (r.what != "fail" || r.ForGood || !strings.Contains(r.Error, "the sky is falling")) {
			t.Errorf("got %+v", r)
		}
	}
}

func TestUnknownKind(t *testing.T) {
	t.Parallel()
	q := newWorkerQueue(t, 1, leasedJob{ID: "j", Kind: "mystery"})
	workerStart(t, q, nil)
	if r := q.waitForReports(t, 1)[0]; r.what != "fail" || !r.ForGood || !strings.Contains(r.Error, "mystery") {
		t.Errorf("got %+v", r)
	}
}

func TestHandlerErrors(t *testing.T) {
	t.Parallel()
	q := newWorkerQueue(t, 2, leasedJob{ID: "again", Kind: "again"}, leasedJob{ID: "never", Kind: "never"})
	workerStart(t, q, map[string]jobHandler{
		// The queue refuses text with these characters in it, and then the failure could never be reported.
		"again": func(context.Context, leasedJob) error {
			return errors.New("odd \x00 \xff \uFFFD" + strings.Repeat("é", 100_000))
		},
		"never": func(context.Context, leasedJob) error {
			return fmt.Errorf("wrapped: %w", forGood(io.ErrUnexpectedEOF))
		},
	})
	for _, r := range q.waitForReports(t, 2) {
		if r.what != "fail" || r.ForGood != (r.job == "never") {
			t.Errorf("got %s %s, for good: %v", r.what, r.job, r.ForGood)
		}
		if strings.ContainsAny(r.Error, "\x00\uFFFD") || len(r.Error) > 5000 || len(r.Error) == 0 {
			t.Errorf("%s: %d bytes of error text: %.40q", r.job, len(r.Error), r.Error)
		}
	}
	if err := forGood(io.ErrUnexpectedEOF); !errors.Is(err, io.ErrUnexpectedEOF) || err.Error() != io.ErrUnexpectedEOF.Error() {
		t.Error("forGood hides the error inside")
	}
	if forGood(nil) != nil {
		t.Error("forGood(nil) is an error")
	}
}

func TestWorkerStopsPolitely(t *testing.T) {
	t.Parallel()
	q := newWorkerQueue(t, 2, leasedJob{ID: "1", Kind: "work"}, leasedJob{ID: "2", Kind: "work"}, leasedJob{ID: "3", Kind: "work"})
	started, finish := make(chan struct{}, 3), make(chan struct{})
	stop, ended := workerStart(t, q, map[string]jobHandler{"work": func(ctx context.Context, _ leasedJob) error {
		started <- struct{}{}
		<-finish
		return ctx.Err()
	}})
	<-started
	<-started
	stop()
	select {
	case <-ended:
		t.Error("run returned while jobs were running")
	case <-time.After(1500 * time.Millisecond): // longer than the lease: it must still be renewed
	}
	close(finish)
	<-ended
	q.look(func() {
		if len(q.reports) != 2 || q.reports[0].what != "complete" || q.reports[1].what != "complete" || len(q.waiting) != 1 {
			t.Errorf("reports %+v, still waiting %+v", q.reports, q.waiting)
		}
	})
}

func TestWorkerStopsWhileAsking(t *testing.T) {
	t.Parallel()
	polling := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body) // net/http notices a client that hangs up only after the body was read
		polling <- struct{}{}
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	stop, ended := workerStart(t, &workerQueue{url: srv.URL, slots: 1}, nil)
	<-polling
	stop()
	select {
	case <-ended:
	case <-time.After(time.Second):
		t.Error("the worker finished its long poll before it stopped")
	}
}

func TestWorkerSurvivesOutage(t *testing.T) {
	t.Parallel()
	q := newWorkerQueue(t, 1, leasedJob{ID: "j", Kind: "work"})
	q.unreachable.Store(true)
	workerStart(t, q, map[string]jobHandler{"work": func(context.Context, leasedJob) error { return nil }})
	time.Sleep(200 * time.Millisecond)
	q.unreachable.Store(false)
	q.waitForReports(t, 1)
}

func TestClientAdd(t *testing.T) {
	t.Parallel()
	status := http.StatusCreated
	var got obj
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		got = decodeObj(t, raw)
		if r.URL.Path != "/v1/jobs" || r.Header.Get("Authorization") != "Bearer "+testProducer {
			workerProblem(w, 401, "unauthorized")
		} else if status >= 400 {
			workerProblem(w, status, "unique_key_reused")
		} else {
			writeJSON(w, status, job{ID: "id-1", State: "ready"})
		}
	}))
	t.Cleanup(srv.Close)
	c := newClient(srv.URL, testProducer)
	for _, status = range []int{201, 200} {
		j, err := c.add(t.Context(), newJob{Queue: "q", Kind: "k", Payload: json.RawMessage(`{"a":1}`)})
		if err != nil || j.ID != "id-1" || j.State != "ready" {
			t.Errorf("%d: %+v %v", status, j, err)
		}
	}
	if len(got) != 3 { // what wasn't given must be left out, so that the queue's defaults apply
		t.Errorf("sent %v", got)
	}
	status = 422
	var p *problem
	if _, err := c.add(t.Context(), newJob{}); !errors.As(err, &p) || p.Code != "unique_key_reused" || p.Status != 422 {
		t.Errorf("got %v", err)
	}
	// The text of a network error ends up in logs. It must not bring a lease's token along.
	srv.Close()
	if err := c.complete(t.Context(), "secret-token"); err == nil || strings.Contains(err.Error(), "secret") {
		t.Errorf("got %v", err)
	}
}
