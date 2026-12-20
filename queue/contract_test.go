package main

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The description and the server must list the same operations. Indentation is enough to find them:
// two spaces before a path, four before a method.
func TestOpenAPIMatchesRoutes(t *testing.T) {
	raw, err := os.ReadFile("openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var described, served []string
	path := ""
	for _, line := range strings.Split(string(raw), "\n") {
		if m := regexp.MustCompile(`^  (/\S*):\s*$`).FindStringSubmatch(line); m != nil {
			path = m[1]
		} else if m := regexp.MustCompile(`^    (get|post|put|patch|delete):\s*$`).FindStringSubmatch(line); m != nil && path != "" {
			described = append(described, strings.ToUpper(m[1])+" "+path)
		} else if regexp.MustCompile(`^\S`).MatchString(line) {
			path = ""
		}
	}
	a := newApp(nil, nil, config{})
	for _, rt := range a.routeTable() {
		served = append(served, rt.method+" "+rt.path)
	}
	slices.Sort(described)
	slices.Sort(served)
	if !slices.Equal(described, served) {
		t.Errorf("openapi.yaml: %q\nserver:       %q", described, served)
	}
}

// TestAccessMatrix asks every route with no token, a wrong one, the producer's and the worker's. A new route
// fails the test until it has a row.
func TestAccessMatrix(t *testing.T) {
	t.Parallel()
	a := newTestApp(t)
	type want [4]bool // is this caller let in?
	producer, worker, all := want{2: true}, want{3: true}, want{true, true, true, true}
	table := map[string]want{
		"POST /v1/jobs":                    producer,
		"GET /v1/jobs":                     producer,
		"GET /v1/jobs/{id}":                producer,
		"DELETE /v1/jobs/{id}":             producer,
		"POST /v1/jobs/{id}/retry":         producer,
		"POST /v1/schedules":               producer,
		"GET /v1/schedules":                producer,
		"DELETE /v1/schedules/{id}":        producer,
		"POST /v1/leases":                  worker,
		"POST /v1/leases/{token}/renew":    worker,
		"POST /v1/leases/{token}/complete": worker,
		"POST /v1/leases/{token}/fail":     worker,
		"GET /healthz":                     all,
		"GET /readyz":                      all,
		"GET /metrics":                     all,
	}
	for _, rt := range a.routeTable() {
		row, ok := table[rt.method+" "+rt.path]
		if !ok {
			t.Errorf("%s %s has no row in this table", rt.method, rt.path)
			continue
		}
		for i, token := range []string{"", "wrong", testProducer, testWorker} {
			status, _ := a.do(rt.method, rt.path, token, nil)
			if (status != 401) != row[i] {
				t.Errorf("%s %s with token %q: %d", rt.method, rt.path, token, status)
			}
		}
	}
}
