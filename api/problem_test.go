package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// logged returns an App without a database, and the buffer its logs go to.
func logged() (*App, *bytes.Buffer) {
	var buf bytes.Buffer
	return newApp(nil, slog.New(slog.NewJSONHandler(&buf, nil))), &buf
}

func serveOne(h http.Handler, r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestProblemShape(t *testing.T) {
	a, _ := logged()
	w := serveOne(a.routes(), httptest.NewRequest("GET", "/nope", nil))
	if w.Code != 404 || w.Header().Get("Content-Type") != "application/problem+json" {
		t.Fatalf("got %d %q", w.Code, w.Header().Get("Content-Type"))
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"type", "title", "status", "code"} {
		if body[k] == nil {
			t.Errorf("missing %q in %v", k, body)
		}
	}
}

func TestWrongMethod(t *testing.T) {
	a, _ := logged()
	w := serveOne(a.routes(), httptest.NewRequest("DELETE", "/healthz", nil))
	if w.Code != 405 || w.Header().Get("Allow") != "GET" {
		t.Fatalf("got %d, Allow %q", w.Code, w.Header().Get("Allow"))
	}
}

func TestDecodeRejects(t *testing.T) {
	a, _ := logged()
	h := a.middleware(a.handle(func(w http.ResponseWriter, r *http.Request) error {
		var dst struct {
			Name string `json:"name"`
			N    int64  `json:"n"`
		}
		if err := decode(w, r, &dst); err != nil {
			return err
		}
		return writeJSON(w, 200, dst)
	}))
	cases := []struct {
		name, body string
		want       int
	}{
		{"good", `{"name":"a","n":1}`, 200},
		{"a backslash then u0000 is ordinary text", `{"name":"\\u0000"}`, 200},
		{"unknown field", `{"nmae":"a"}`, 400},
		{"two values", `{"name":"a"}{"name":"b"}`, 400},
		{"wrong type", `{"name":1}`, 400},
		{"fraction", `{"n":1.5}`, 400},
		{"not an object", `null`, 400},
		{"empty", ``, 400},
		{"NUL", `{"name":"a\u0000b"}`, 400},
		{"text that isn't UTF-8", "{\"name\":\"a\xffb\"}", 400},
		{"half a surrogate pair", `{"name":"a\ud800b"}`, 400},
		{"other languages", `{"name":"नमस्ते café 😀"}`, 200},
		{"too big", `{"name":"` + strings.Repeat("x", 65<<10) + `"}`, 413},
	}
	for _, c := range cases {
		w := serveOne(h, httptest.NewRequest("POST", "/", strings.NewReader(c.body)))
		if w.Code != c.want {
			t.Errorf("%s: got %d, want %d: %s", c.name, w.Code, c.want, w.Body)
		}
	}
}

func TestInternalErrorsAreHidden(t *testing.T) {
	a, logs := logged()
	h := a.middleware(a.handle(func(http.ResponseWriter, *http.Request) error { return errors.New("secret") }))
	w := serveOne(h, httptest.NewRequest("GET", "/", nil))
	if w.Code != 500 || strings.Contains(w.Body.String(), "secret") {
		t.Fatalf("got %d %s", w.Code, w.Body)
	}
	id := w.Header().Get("X-Request-ID")
	if !strings.Contains(logs.String(), "secret") || !strings.Contains(logs.String(), id) {
		t.Fatalf("log lacks the error or the request id %q: %s", id, logs)
	}
}
