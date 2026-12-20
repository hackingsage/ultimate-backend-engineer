package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestPanicBecomes500(t *testing.T) {
	a, _ := logged()
	calls := 0
	srv := httptest.NewServer(a.middleware(a.handle(func(w http.ResponseWriter, r *http.Request) error {
		if calls++; calls == 1 {
			panic("boom")
		}
		return writeJSON(w, 200, "ok")
	})))
	defer srv.Close()
	for i, want := range []int{500, 200} {
		resp, err := http.Get(srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("request %d: got %d, want %d", i+1, resp.StatusCode, want)
		}
	}
}

func TestRequestID(t *testing.T) {
	a, _ := logged()
	for sent, kept := range map[string]bool{"": false, "abc-123_X": true, "bad id\n": false} {
		r := httptest.NewRequest("GET", "/healthz", nil)
		r.Header.Set("X-Request-ID", sent)
		got := serveOne(a.routes(), r).Header().Get("X-Request-ID")
		if got == "" || (got == sent) != kept {
			t.Errorf("sent %q, got %q", sent, got)
		}
	}
}
