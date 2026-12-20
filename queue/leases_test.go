package main

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"
)

// take claims up to n jobs of queue "q".
func (a *testApp) take(t *testing.T, n int) []lease {
	t.Helper()
	got, err := a.claim(context.Background(), "q", "w", n)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// report sends renew, complete or fail for a lease, and returns the status and error code.
func (a *testApp) report(token, what string, body any) (int, string) {
	status, raw := a.do("POST", "/v1/leases/"+token+"/"+what, testWorker, body)
	return status, code(raw)
}

// ANCHOR: claim_once
func TestClaimOnce(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	a.exec(t, "insert into jobs (queue, kind, payload) select 'q', 'test', '1' from generate_series(1, 1000)")
	var mu sync.Mutex
	times := map[string]int{}
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			for {
				got, err := a.claim(context.Background(), "q", "w", 7)
				if err != nil || len(got) > 7 {
					t.Errorf("%d jobs, %v", len(got), err)
				}
				if len(got) == 0 {
					return
				}
				mu.Lock()
				for _, l := range got {
					times[l.Job.ID]++
				}
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if len(times) != 1000 {
		t.Errorf("%d different jobs were claimed, want 1000", len(times))
	}
	for id, n := range times {
		if n != 1 {
			t.Errorf("job %s was claimed %d times", id, n)
		}
	}
}

// ANCHOR_END: claim_once

func TestClaimOrderAndTime(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	a.addJob(t, obj{"run_at": time.Now().Add(time.Hour)})
	later := a.addJob(t, obj{"run_at": time.Now().Add(-time.Minute)})
	first := a.addJob(t, obj{"run_at": time.Now().Add(-time.Hour)})
	a.addJob(t, obj{"queue": "other"})
	if got := a.take(t, 1); len(got) != 1 || got[0].Job.ID != first || got[0].Job.Attempt != 1 || got[0].LeaseSeconds != 30 {
		t.Errorf("%v", got)
	}
	if got := a.take(t, 10); len(got) != 1 || got[0].Job.ID != later {
		t.Errorf("%v", got)
	}
}

func TestClaimDoesNotWait(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	ctx := context.Background()
	held := a.addJob(t, nil)
	free := a.addJob(t, nil)
	tx, err := a.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "select 1 from jobs where id = $1 for update", held); err != nil {
		t.Fatal(err)
	}
	quick, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	got, err := a.claim(quick, "q", "w", 10)
	if err != nil || len(got) != 1 || got[0].Job.ID != free {
		t.Errorf("%v %v", got, err)
	}
}

func TestClaimUsesIndex(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	ctx := context.Background()
	a.exec(t, `insert into jobs (queue, kind, payload, state, finished_at)
		select 'q' || n % 50, 'test', '1', case when n % 100 < 50 then 'ready' else 'done' end, case when n % 100 >= 50 then now() end
		from generate_series(1, 40000) n`)
	a.exec(t, "analyze jobs")
	rows, err := a.pool.Query(ctx, "explain "+claimSQL, "q7", 10, "w", 30.0, retireDays)
	if err != nil {
		t.Fatal(err)
	}
	var plan strings.Builder
	for rows.Next() {
		var line string
		rows.Scan(&line)
		plan.WriteString(line + "\n")
	}
	if rows.Err() != nil || !strings.Contains(plan.String(), "jobs_ready_idx") || strings.Contains(plan.String(), "Seq Scan") {
		t.Errorf("%v\n%s", rows.Err(), &plan)
	}
}

func TestCompleteTwice(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	id := a.addJob(t, nil)
	token := a.take(t, 1)[0].Token
	for range 2 { // the first answer may have been lost on the way
		if status, c := a.report(token, "complete", nil); status != 200 {
			t.Errorf("%d %s", status, c)
		}
	}
	if got := a.view(t, id); got["state"] != "done" || got["finished_at"] == nil {
		t.Errorf("%v", got)
	}
	if status, c := a.report(token, "fail", obj{"error": "x"}); status != 409 || c != "lease_lost" {
		t.Errorf("failing a done job: %d %s", status, c)
	}
}

// ANCHOR: stale
func TestStaleWorker(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	id := a.addJob(t, nil)
	slow := a.take(t, 1)[0].Token

	a.exec(t, "update jobs set lease_until = now() - interval '1 second'") // the slow worker stayed away too long
	if n, err := a.expireLeases(context.Background()); n != 1 || err != nil {
		t.Fatal(n, err)
	}
	a.exec(t, "update jobs set run_at = now()") // skip the wait before the retry
	second := a.take(t, 1)
	if len(second) != 1 || second[0].Job.ID != id || second[0].Job.Attempt != 2 {
		t.Fatalf("%v", second)
	}

	for _, what := range []string{"renew", "complete", "fail"} {
		if status, c := a.report(slow, what, obj{"error": "late"}); status != 409 || c != "lease_lost" {
			t.Errorf("the slow worker's %s: %d %s", what, status, c)
		}
	}
	if status, c := a.report(second[0].Token, "complete", nil); status != 200 {
		t.Errorf("the second worker: %d %s", status, c)
	}
}

// ANCHOR_END: stale

func TestRenew(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	a.addJob(t, nil)
	token := a.take(t, 1)[0].Token
	a.exec(t, "update jobs set lease_until = now() + interval '1 second'")
	if status, c := a.report(token, "renew", nil); status != 200 {
		t.Errorf("%d %s", status, c)
	}
	if left := a.number(t, "select extract(epoch from lease_until - now())::bigint from jobs"); left < 25 {
		t.Errorf("%d seconds left", left)
	}
	for _, bad := range []string{"abc", "00000000-0000-4000-8000-000000000000"} {
		if status, c := a.report(bad, "renew", nil); status != 409 || c != "lease_lost" {
			t.Errorf("%s: %d %s", bad, status, c)
		}
	}
}

func TestFailRetries(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	id := a.addJob(t, nil)
	if status, c := a.report(a.take(t, 1)[0].Token, "fail", obj{"error": strings.Repeat("é", 5000)}); status != 200 {
		t.Fatalf("%d %s", status, c)
	}
	got := a.view(t, id)
	if got["state"] != "ready" || got["attempts"] != 1.0 || len([]rune(got["last_error"].(string))) != 1000 {
		t.Errorf("%.200v", got)
	}
	if n := a.number(t, "select count(*) from jobs where run_at between now() - interval '2 seconds' and now() + interval '2 seconds'"); n != 1 {
		t.Error("the first wait must be at most 2 seconds")
	}
}

func TestDeadJobs(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	forGood := a.addJob(t, nil)
	a.report(a.take(t, 1)[0].Token, "fail", obj{"error": "no such account", "for_good": true})
	last := a.addJob(t, obj{"max_attempts": 1})
	a.report(a.take(t, 1)[0].Token, "fail", obj{"error": "again"})
	expired := a.addJob(t, obj{"max_attempts": 1})
	a.take(t, 1)
	a.exec(t, "update jobs set lease_until = now() where state = 'leased'")
	if _, err := a.expireLeases(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{forGood, last, expired} {
		if got := a.view(t, id); got["state"] != "dead" || got["last_error"] == nil || got["finished_at"] == nil {
			t.Errorf("%v", got)
		}
	}
}

func TestRerunDead(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	id := a.addJob(t, nil)
	if status, raw := a.do("POST", "/v1/jobs/"+id+"/retry", testProducer, nil); status != 409 || code(raw) != "not_dead" {
		t.Errorf("a ready job: %d %s", status, raw)
	}
	kill := func() { a.report(a.take(t, 1)[0].Token, "fail", obj{"error": "x", "for_good": true}) }
	kill()
	if status, raw := a.do("POST", "/v1/jobs/"+id+"/retry", testProducer, nil); status != 200 {
		t.Fatalf("%d %s", status, raw)
	}
	if got := a.view(t, id); got["state"] != "ready" || got["attempts"] != 0.0 || got["finished_at"] != nil {
		t.Errorf("%v", got)
	}
	kill()
	a.exec(t, "update jobs set first_attempt_at = now() - interval '14 days 1 minute'")
	if status, raw := a.do("POST", "/v1/jobs/"+id+"/retry", testProducer, nil); status != 409 || code(raw) != "too_old" {
		t.Errorf("an old one: %d %s", status, raw)
	}
}

func TestDeleteOld(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	a.exec(t, `insert into jobs (queue, kind, payload, state, finished_at)
		select 'q', state || days, '1', state, now() - make_interval(days => days)
		from unnest(array['done', 'cancelled', 'dead']) state, unnest(array[6, 8, 29, 31]) days, generate_series(1, 300)`)
	a.exec(t, "insert into jobs (queue, kind, payload, created_at, run_at) values ('q', 'old but ready', '1', '2020-01-01', '2020-01-01')")
	n, err := a.deleteOld(context.Background())
	if err != nil || n != 7*300 { // done and cancelled of 8, 29 and 31 days, dead of 31
		t.Errorf("deleted %d, %v", n, err)
	}
	if left := a.number(t, "select count(distinct kind) from jobs"); left != 6 {
		t.Errorf("%d kinds left", left)
	}
}

func TestBackoff(t *testing.T) {
	for attempt, limit := range map[int]time.Duration{1: 2 * time.Second, 2: 4 * time.Second, 3: 8 * time.Second, 11: 2048 * time.Second, 12: time.Hour, 25: time.Hour} {
		if got := backoff(attempt, 1); got != limit {
			t.Errorf("attempt %d: at most %v, want %v", attempt, got, limit)
		}
		if got := backoff(attempt, 0); got != 0 {
			t.Errorf("attempt %d: at least %v, want 0", attempt, got)
		}
	}
}
