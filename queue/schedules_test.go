package main

import (
	"context"
	"sync"
	"testing"
	"time"
)

func (a *testApp) addSchedule(t *testing.T, cron string) string {
	t.Helper()
	status, raw := a.do("POST", "/v1/schedules", testProducer,
		obj{"name": "nightly", "cron": cron, "queue": "q", "kind": "test", "payload": obj{"n": 1}, "max_attempts": 3})
	if status != 201 {
		t.Fatalf("%d %s", status, raw)
	}
	return decodeObj(t, raw)["id"].(string)
}

func TestScheduleCreatesJob(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	a.addSchedule(t, "* * * * *")
	if err := a.runSchedules(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := a.number(t, "select count(*) from jobs"); n != 0 {
		t.Error("it ran before its time")
	}
	a.exec(t, "update schedules set next_at = date_trunc('minute', now())")
	if err := a.runSchedules(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := a.take(t, 5); len(got) != 1 || string(got[0].Job.Payload) != `{"n": 1}` {
		t.Errorf("%v", got)
	}
	if n := a.number(t, "select count(*) from schedules where next_at > now()"); n != 1 {
		t.Error("the next time wasn't set")
	}
}

// ANCHOR: two_schedulers
func TestTwoSchedulers(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	a.addSchedule(t, "* * * * *")
	a.exec(t, "update schedules set next_at = date_trunc('minute', now())")
	// Nobody can add a job while we hold this lock. So everybody who got past the schedule is now waiting
	// at the same point, and they really do overlap.
	ctx := context.Background()
	gate, err := a.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer gate.Rollback(ctx)
	if _, err := gate.Exec(ctx, "lock table jobs in share mode"); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			if err := a.runSchedules(ctx); err != nil {
				t.Error(err)
			}
		})
	}
	time.Sleep(300 * time.Millisecond)
	gate.Rollback(ctx)
	wg.Wait()
	if n := a.number(t, "select count(*) from jobs"); n != 1 {
		t.Errorf("%d jobs, want 1", n)
	}
}

// ANCHOR_END: two_schedulers

func TestAfterOutage(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	a.addSchedule(t, "0 9 * * *")
	a.exec(t, "update schedules set next_at = date_trunc('day', now() at time zone 'UTC') at time zone 'UTC' - interval '3 days' + interval '9 hours'")
	if err := a.runSchedules(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := a.number(t, "select count(*) from jobs where scheduled_for between now() - interval '24 hours' and now()"); n != 1 {
		t.Error("want the latest missed time")
	}
	if n := a.number(t, "select count(*) from jobs"); n != 1 {
		t.Errorf("%d jobs, want 1", n)
	}
}

func TestScheduleValidation(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	good := obj{"name": "n", "cron": "* * * * *", "queue": "q", "kind": "k", "payload": 1}
	for field, bad := range map[string]any{"name": "N!", "cron": "0 0 30 2 *", "queue": "", "kind": "", "max_attempts": 0} {
		body := obj{field: bad}
		for k, v := range good {
			if _, set := body[k]; !set {
				body[k] = v
			}
		}
		if status, raw := a.do("POST", "/v1/schedules", testProducer, body); status != 422 {
			t.Errorf("%s: %d %s", field, status, raw)
		}
	}
	a.do("POST", "/v1/schedules", testProducer, good)
	if status, raw := a.do("POST", "/v1/schedules", testProducer, good); status != 409 || code(raw) != "name_taken" {
		t.Errorf("%d %s", status, raw)
	}
}

func TestDeleteSchedule(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	id := a.addSchedule(t, "* * * * *")
	a.exec(t, "update schedules set next_at = $1", time.Now().Add(-time.Minute))
	if err := a.runSchedules(context.Background()); err != nil {
		t.Fatal(err)
	}
	if status, _ := a.do("DELETE", "/v1/schedules/"+id, testProducer, nil); status != 204 {
		t.Errorf("%d", status)
	}
	if status, _ := a.do("DELETE", "/v1/schedules/"+id, testProducer, nil); status != 404 {
		t.Errorf("twice: %d", status)
	}
	if n := a.number(t, "select count(*) from jobs"); n != 1 {
		t.Error("its job is gone")
	}
}
