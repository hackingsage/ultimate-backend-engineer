package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// startServer runs the whole program's serve until the test ends or stop is called.
func startServer(t *testing.T, c config) (public, private string, stop func() error) {
	t.Helper()
	plenty := rate{1e9, 1e9}
	c.Listen, c.Admin, c.Limits = freeAddr(t), freeAddr(t), limitsConfig{plenty, plenty, plenty}
	if err := c.check(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- serve(ctx, c, slog.New(slog.DiscardHandler)) }()
	waitFor(t, "the gateway", func() bool { return len(served) > 0 || get(t, http.DefaultClient, "http://"+c.Admin+"/healthz") == 200 })
	var result error
	stopped := false
	stop = func() error {
		if !stopped {
			stopped = true
			cancel()
			result = <-served
		}
		return result
	}
	t.Cleanup(func() {
		if err := stop(); err != nil {
			t.Error(err)
		}
	})
	return c.Listen, c.Admin, stop
}

func get(t *testing.T, client *http.Client, url string) int {
	t.Helper()
	resp, err := client.Get(url)
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

func oneRoute(url string) []routeConfig {
	return []routeConfig{{Prefix: "/v1/", Copies: []string{url}}}
}

func TestHTTPS(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := writeDevCert(dir); err != nil {
		t.Fatal(err)
	}
	proto := make(chan string, 1)
	copy := newFakeCopy(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/x" { // and not a health check
			proto <- r.Header.Get("X-Forwarded-Proto")
		}
	})
	public, _, _ := startServer(t, config{Cert: filepath.Join(dir, "cert.pem"), Key: filepath.Join(dir, "key.pem"), Routes: oneRoute(copy.URL)})
	url := "https://" + public + "/v1/x"

	pem, _ := os.ReadFile(filepath.Join(dir, "cert.pem"))
	trusted := x509.NewCertPool()
	trusted.AppendCertsFromPEM(pem)
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: trusted}, ForceAttemptHTTP2: true}}
	resp, err := client.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 || resp.ProtoMajor != 2 || <-proto != "https" {
		t.Errorf("%d over %s", resp.StatusCode, resp.Proto)
	}
	if status := get(t, http.DefaultClient, url); status != 0 {
		t.Errorf("a client that doesn't know our certificate got %d", status)
	}
}

func TestPrivatePort(t *testing.T) {
	t.Parallel()
	copy := newFakeCopy(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/readyz" {
			w.WriteHeader(503)
		}
	})
	public, private, _ := startServer(t, config{Routes: oneRoute(copy.URL)})
	public, private = "http://"+public, "http://"+private
	get(t, http.DefaultClient, public+"/v1/x")
	for _, path := range []string{"/metrics", "/healthz", "/readyz"} {
		if status := get(t, http.DefaultClient, public+path); status != 404 {
			t.Errorf("the public can see %s: %d", path, status)
		}
	}
	waitFor(t, "the health check to fail twice", func() bool { return get(t, http.DefaultClient, private+"/readyz") == 503 })
	resp, err := http.Get(private + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	text, _ := io.ReadAll(resp.Body)
	for _, want := range []string{`http_requests_total{route="/v1/",method="GET",status="200"} 1`, `http_requests_total{route="none",method="GET",status="404"} 3`,
		`gateway_copy_state{copy="` + copy.URL + `",state="unhealthy"} 1`, `gateway_tries_total{copy="` + copy.URL + `",outcome="good"} 1`} {
		if !strings.Contains(string(text), want+"\n") {
			t.Errorf("missing %s in\n%s", want, text)
		}
	}
}

func TestShutdownLetsRequestsFinish(t *testing.T) {
	t.Parallel()
	arrived, finish := make(chan bool, 1), make(chan bool)
	copy := newFakeCopy(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/slow" {
			arrived <- true
			<-finish
		}
	})
	public, _, stop := startServer(t, config{Routes: oneRoute(copy.URL)})
	status := make(chan int, 1)
	go func() { status <- get(t, http.DefaultClient, "http://"+public+"/v1/slow") }()
	<-arrived
	time.AfterFunc(300*time.Millisecond, func() { close(finish) })
	if err := stop(); err != nil {
		t.Error(err)
	}
	if got := <-status; got != 200 {
		t.Errorf("the request in progress got %d", got)
	}
}
