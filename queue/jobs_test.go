package main

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
)

// addJob adds a job and returns its id.
func (a *testApp) addJob(t *testing.T, body obj) string {
	t.Helper()
	full := obj{"queue": "q", "kind": "test", "payload": obj{"n": 1}}
	for k, v := range body {
		full[k] = v
	}
	status, raw := a.do("POST", "/v1/jobs", testProducer, full)
	if status != 201 {
		t.Fatalf("add: %d %s", status, raw)
	}
	return decodeObj(t, raw)["id"].(string)
}

func (a *testApp) view(t *testing.T, id string) obj {
	t.Helper()
	status, raw := a.do("GET", "/v1/jobs/"+id, testProducer, nil)
	if status != 200 {
		t.Fatalf("view: %d %s", status, raw)
	}
	return decodeObj(t, raw)
}

func (a *testApp) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := a.pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

func TestAddAndViewJob(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	got := a.view(t, a.addJob(t, obj{"payload": obj{"to": "नमस्ते", "n": 5}}))
	if got["state"] != "ready" || got["attempts"] != 0.0 || got["max_attempts"] != 10.0 || fmt.Sprint(got["payload"]) != "map[n:5 to:नमस्ते]" {
		t.Errorf("%v", got)
	}
	for _, id := range []string{"abc", "00000000-0000-7000-8000-000000000000"} {
		if status, _ := a.do("GET", "/v1/jobs/"+id, testProducer, nil); status != 404 {
			t.Errorf("%s: %d", id, status)
		}
	}
}

func TestAddValidation(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	for body, want := range map[string]int{
		`{"queue":"q","kind":"k","payload":null}`:                                              201, // null is a value like any other
		`{"queue":"q","kind":"k"}`:                                                             422,
		`{"queue":"","kind":"k","payload":1}`:                                                  422,
		`{"queue":"Q W","kind":"k","payload":1}`:                                               422,
		`{"queue":"` + strings.Repeat("q", 65) + `","kind":"k","payload":1}`:                   422,
		`{"queue":"q","kind":"k!","payload":1}`:                                                422,
		`{"queue":"q","kind":"k","payload":1,"max_attempts":0}`:                                422,
		`{"queue":"q","kind":"k","payload":1,"max_attempts":26}`:                               422,
		`{"queue":"q","kind":"k","payload":1,"unique_key":""}`:                                 422,
		`{"queue":"q","kind":"k","payload":1,"unique_key":"` + strings.Repeat("u", 256) + `"}`: 422,
		`{"queue":"q","kind":"k","payload":1,"run_at":"tomorrow"}`:                             400,
		`{"queue":"q","kind":"k","payload":{"a":"\u0000"}}`:                                    400,
		"{\"queue\":\"q\",\"kind\":\"k\",\"payload\":\"\xff\"}":                                400,
		`{"queue":"q","kind":"k","payload":"` + strings.Repeat("x", 65<<10) + `"}`:             413,
	} {
		if status, raw := a.do("POST", "/v1/jobs", testProducer, body); status != want {
			t.Errorf("%.80s: got %d, want %d: %s", body, status, want, raw)
		}
	}
}

func TestUniqueKey(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	body := obj{"queue": "q", "kind": "k", "payload": obj{"a": 1, "b": 2}, "unique_key": "order-7"}
	var mu sync.Mutex
	ids, statuses := map[any]int{}, map[int]int{}
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			status, raw := a.do("POST", "/v1/jobs", testProducer, body)
			mu.Lock()
			defer mu.Unlock()
			ids[decodeObj(t, raw)["id"]]++
			statuses[status]++
		})
	}
	wg.Wait()
	if len(ids) != 1 || statuses[201] != 1 || statuses[200] != 19 {
		t.Errorf("ids %v, statuses %v", ids, statuses)
	}
	body["payload"] = obj{"a": 1, "b": 3}
	if status, raw := a.do("POST", "/v1/jobs", testProducer, body); status != 422 || code(raw) != "unique_key_reused" {
		t.Errorf("%d %s", status, raw)
	}
	body["queue"] = "other" // keys belong to a queue
	if status, _ := a.do("POST", "/v1/jobs", testProducer, body); status != 201 {
		t.Errorf("other queue: %d", status)
	}
}

func TestListJobs(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	var want []string
	for range 5 {
		want = append([]string{a.addJob(t, nil)}, want...) // newest first
	}
	a.addJob(t, obj{"queue": "other"})
	var got []string
	for path := "/v1/jobs?queue=q&state=ready&limit=2"; path != ""; {
		status, raw := a.do("GET", path, testProducer, nil)
		if status != 200 {
			t.Fatalf("%d %s", status, raw)
		}
		page := decodeObj(t, raw)
		for _, j := range page["jobs"].([]any) {
			got = append(got, j.(obj)["id"].(string))
		}
		path = ""
		if next, ok := page["next_cursor"].(string); ok {
			path = "/v1/jobs?queue=q&state=ready&limit=2&cursor=" + next
		}
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("got %v\nwant %v", got, want)
	}
	for _, q := range []string{"limit=0", "limit=101", "cursor=x", "state=lost"} {
		if status, _ := a.do("GET", "/v1/jobs?"+q, testProducer, nil); status != 400 {
			t.Errorf("%s: %d", q, status)
		}
	}
}

func TestCancel(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	id := a.addJob(t, nil)
	if status, _ := a.do("DELETE", "/v1/jobs/"+id, testProducer, nil); status != 204 {
		t.Errorf("ready: %d", status)
	}
	if got := a.view(t, id); got["state"] != "cancelled" || got["finished_at"] == nil {
		t.Errorf("%v", got)
	}
	id = a.addJob(t, nil)
	a.take(t, 1)
	if status, raw := a.do("DELETE", "/v1/jobs/"+id, testProducer, nil); status != 409 || code(raw) != "already_tried" {
		t.Errorf("leased: %d %s", status, raw)
	}
}
