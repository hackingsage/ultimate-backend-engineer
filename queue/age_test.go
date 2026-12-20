package main

import (
	"context"
	"strings"
	"testing"
)

// The ledger forgets an idempotency key after 30 days. These tests make sure that no job gets that old.

func TestFirstAttemptIsKept(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	id := a.addJob(t, nil)
	a.take(t, 1)
	a.exec(t, "update jobs set first_attempt_at = now() - interval '5 days', lease_until = now()")
	was := a.view(t, id)["first_attempt_at"]
	if _, err := a.expireLeases(context.Background()); err != nil {
		t.Fatal(err)
	}
	a.exec(t, "update jobs set run_at = now()")
	a.report(a.take(t, 1)[0].Token, "fail", obj{"error": "x", "for_good": true})
	if got := a.view(t, id)["first_attempt_at"]; got != was {
		t.Errorf("a second attempt changed it from %v to %v", was, got)
	}
	a.do("POST", "/v1/jobs/"+id+"/retry", testProducer, nil)
	a.take(t, 1)
	if got := a.view(t, id)["first_attempt_at"]; got != was {
		t.Errorf("running it again changed it from %v to %v", was, got)
	}
}

// ANCHOR: too_old

// No worker ran for weeks. The job was tried once before that, and nobody knows how it ended.
func TestOldJobIsNotTriedAgain(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	tried, fresh := a.addJob(t, nil), a.addJob(t, nil)
	a.exec(t, "update jobs set attempts = 1, first_attempt_at = now() - interval '20 days 1 minute' where id = $1", tried)
	a.exec(t, "update jobs set created_at = now() - interval '1 year', run_at = now() - interval '1 year' where id = $1", fresh)
	if got := a.take(t, 10); len(got) != 1 || got[0].Job.ID != fresh {
		t.Errorf("%v: want only the job that was never tried", got)
	}
	if err := a.retireOld(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := a.view(t, tried); got["state"] != "dead" || !strings.Contains(got["last_error"].(string), "may have been done") {
		t.Errorf("%v", got)
	}
}

// ANCHOR_END: too_old

func TestCancelAfterAnAttempt(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	id := a.addJob(t, nil)
	a.report(a.take(t, 1)[0].Token, "fail", obj{"error": "no answer"}) // it may have worked all the same
	if status, raw := a.do("DELETE", "/v1/jobs/"+id, testProducer, nil); status != 409 || code(raw) != "already_tried" {
		t.Errorf("%d %s", status, raw)
	}
	if got := a.view(t, id); got["state"] != "ready" {
		t.Errorf("%v", got)
	}
}

func TestUniqueKeyComparesEverything(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	job := func(change obj) obj {
		body := obj{"queue": "q", "kind": "k", "payload": 1, "run_at": "2030-01-01T10:00:00Z", "max_attempts": 5, "unique_key": "u"}
		for k, v := range change {
			body[k] = v
		}
		return body
	}
	a.do("POST", "/v1/jobs", testProducer, job(nil))
	for _, same := range []string{"2030-01-01T10:00:00+00:00", "2030-01-01T15:30:00+05:30"} {
		if status, raw := a.do("POST", "/v1/jobs", testProducer, job(obj{"run_at": same})); status != 200 {
			t.Errorf("%s is the same moment: %d %s", same, status, raw)
		}
	}
	for _, change := range []obj{{"kind": "other"}, {"run_at": "2030-01-01T10:00:01Z"}, {"max_attempts": 6}, {"payload": 2}} {
		if status, raw := a.do("POST", "/v1/jobs", testProducer, job(change)); status != 422 || code(raw) != "unique_key_reused" {
			t.Errorf("%v: %d %s", change, status, raw)
		}
	}
}

func TestValuesPostgresOrJSONCannotHold(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	for _, body := range []string{
		`{"queue":"q","kind":"k","payload":1,"run_at":"9999-12-31T23:59:59-10:00"}`,
		`{"queue":"q","kind":"k","payload":1,"run_at":"0000-01-01T00:00:00+10:00"}`,
		`{"queue":"q","kind":"k","payload":1e999999}`,
	} {
		if status, raw := a.do("POST", "/v1/jobs", testProducer, body); status != 422 {
			t.Errorf("%s: %d %s", body, status, raw)
		}
	}
	if status, raw := a.do("POST", "/v1/schedules", testProducer,
		`{"name":"n","cron":"* * * * *","queue":"q","kind":"k","payload":1e999999}`); status != 422 {
		t.Errorf("schedule: %d %s", status, raw)
	}
	if status, raw := a.do("GET", "/v1/jobs", testProducer, nil); status != 200 {
		t.Errorf("listing: %d %s", status, raw)
	}
}
