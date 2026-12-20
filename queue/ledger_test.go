package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	ledgerKey      = "key_of-a-user"
	ledgerAdminKey = "key_of-an-admin"
)

func TestLedgerAnswers(t *testing.T) {
	t.Parallel()
	payload := `{ "amount": 5,  "memo": "a  b" }` // the odd spaces must survive
	check := func(t *testing.T, err error, works, retry bool) {
		t.Helper()
		var p permanent
		if (err == nil) != works || !works && errors.As(err, &p) == retry {
			t.Errorf("worked: %v, want %v. Error: %v, want a retry: %v", err == nil, works, err, retry)
		}
		if err != nil && (strings.Contains(err.Error(), ledgerKey) || strings.Contains(err.Error(), ledgerAdminKey)) {
			t.Errorf("the error gives a key away: %v", err)
		}
	}
	for _, c := range []struct {
		status       int
		works, retry bool
	}{
		{status: 201, works: true}, {status: 200, works: true},
		{status: 500, retry: true}, {status: 502, retry: true}, {status: 503, retry: true}, {status: 429, retry: true},
		{status: 302, retry: true}, // following it would turn the POST into a GET, whose 200 would look like success
		{status: 400}, {status: 401}, {status: 403}, {status: 404}, {status: 409}, {status: 422},
	} {
		t.Run(http.StatusText(c.status), func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				if r.Method != "POST" || r.URL.Path != "/v1/transfers" || string(body) != payload ||
					r.Header.Get("Idempotency-Key") != "job-1" || r.Header.Get("Authorization") != "Bearer "+ledgerKey {
					t.Errorf("got %s %s %v %s", r.Method, r.URL, r.Header, body)
				}
				w.Header().Set("Location", "/elsewhere")
				w.WriteHeader(c.status)
				json.NewEncoder(w).Encode(problem{Code: "some_code", Detail: "some detail"})
			}))
			defer srv.Close()
			err := ledgerHandlers(srv.URL, ledgerKey, ledgerAdminKey)["ledger.transfer"](t.Context(),
				leasedJob{ID: "job-1", Payload: json.RawMessage(payload)})
			check(t, err, c.works, c.retry)
			if err != nil && !strings.Contains(err.Error(), "some_code: some detail") {
				t.Errorf("the ledger's reason is missing: %v", err)
			}
		})
	}
	t.Run("timeout", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.Copy(io.Discard, r.Body)
			<-r.Context().Done()
		}))
		defer srv.Close()
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		check(t, ledgerHandlers(srv.URL, ledgerKey, ledgerAdminKey)["ledger.transfer"](ctx, leasedJob{ID: "job-1"}), false, true)
	})
	t.Run("refused", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(nil)
		srv.Close() // now nobody listens at its address
		check(t, ledgerHandlers(srv.URL, ledgerKey, ledgerAdminKey)["ledger.transfer"](t.Context(), leasedJob{ID: "job-1"}), false, true)
	})
}

func TestLedgerCleanup(t *testing.T) {
	t.Parallel()
	calls, status := 0, 200
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "DELETE" || r.URL.String() != "/v1/idempotency-keys?older_than_days=30" ||
			r.Header.Get("Authorization") != "Bearer "+ledgerAdminKey {
			t.Errorf("got %s %s %v", r.Method, r.URL, r.Header)
		}
		calls++
		writeJSON(w, status, obj{"deleted": 1000, "more": calls < 3, "code": "forbidden"})
	}))
	defer srv.Close()
	cleanup := ledgerHandlers(srv.URL, ledgerKey, ledgerAdminKey)["ledger.cleanup"]
	if err := cleanup(t.Context(), leasedJob{ID: "job-1"}); err != nil || calls != 3 {
		t.Errorf("%d calls, %v", calls, err)
	}
	status = 403
	var p permanent
	if err := cleanup(t.Context(), leasedJob{ID: "job-1"}); !errors.As(err, &p) || calls != 4 {
		t.Errorf("%d calls, %v", calls, err)
	}
}

// ledgerReal is the ledger from ../api, running, with one user who has some money in one account and 0 in another.
type ledgerReal struct {
	url, key, from, to string
	program            string
	env                []string
}

func ledgerStart(t *testing.T, money int) ledgerReal {
	t.Helper()
	program := filepath.Join(t.TempDir(), "api.exe")
	build := exec.Command("go", "build", "-o", program, ".")
	build.Dir = "../api"
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	env := append(os.Environ(), "DATABASE_URL="+testSchema(t)+"&pool_max_conns=10", "ADDR=127.0.0.1:0")
	password := rand.Text()
	for _, args := range [][]string{{"migrate"}, {"create-admin", "admin@example.com"}} {
		cmd := exec.Command(program, args...)
		cmd.Env, cmd.Stdin = env, strings.NewReader(password)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
	}
	server := exec.Command(program, "serve")
	server.Env = env
	stdout, err := server.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { server.Process.Kill(); server.Wait() })
	lines := bufio.NewReader(stdout)
	first, err := lines.ReadBytes('\n')
	if err != nil {
		t.Fatal(err)
	}
	go io.Copy(io.Discard, lines)

	l := ledgerReal{url: "http://" + decodeObj(t, first)["addr"].(string), program: program, env: env}
	login := func(email string) string {
		return l.want(t, "POST", "/v1/sessions", "", obj{"email": email, "password": password})["token"].(string)
	}
	l.want(t, "POST", "/v1/users", "", obj{"email": "user@example.com", "password": password})
	session := login("user@example.com")
	l.key = l.want(t, "POST", "/v1/api-keys", session, obj{"name": "worker", "scope": "write"})["key"].(string)
	l.from = l.want(t, "POST", "/v1/accounts", l.key, obj{"name": "from", "currency": "INR"})["id"].(string)
	l.to = l.want(t, "POST", "/v1/accounts", l.key, obj{"name": "to", "currency": "INR"})["id"].(string)
	l.want(t, "POST", "/v1/deposits", login("admin@example.com"), obj{"to_account": l.from, "amount": money, "currency": "INR"})
	return l
}

func (l ledgerReal) want(t *testing.T, method, path, token string, body any) obj {
	t.Helper()
	raw, _ := json.Marshal(body)
	r, _ := http.NewRequest(method, l.url+path, strings.NewReader(string(raw)))
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("Idempotency-Key", rand.Text())
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ = io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		t.Fatalf("%s %s: %d %s", method, path, resp.StatusCode, raw)
	}
	return decodeObj(t, raw)
}

func (l ledgerReal) received(t *testing.T) any {
	t.Helper()
	return l.want(t, "GET", "/v1/accounts/"+l.to, l.key, nil)["balance"]
}

// pay is the payload of a job that moves this much.
func (l ledgerReal) pay(amount int) json.RawMessage {
	raw, _ := json.Marshal(obj{"from_account": l.from, "to_account": l.to, "amount": amount, "currency": "INR"})
	return raw
}

// answered is how often the ledger has said "201" to a transfer, repeated answers included.
func (l ledgerReal) answered(t *testing.T) (n int) {
	t.Helper()
	resp, err := http.Get(l.url + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	text, _ := io.ReadAll(resp.Body)
	_, after, found := strings.Cut(string(text), `http_requests_total{route="/v1/transfers",method="POST",status="201"} `)
	if _, err := fmt.Sscan(after, &n); !found || err != nil {
		t.Fatalf("no such number in the ledger's metrics: %v", err)
	}
	return n
}

func (l ledgerReal) reconcile(t *testing.T) {
	t.Helper()
	cmd := exec.Command(l.program, "reconcile")
	cmd.Env = l.env
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("the ledger's books: %v\n%s", err, out)
	}
}

// ANCHOR: pays_once

// The worker died after the money moved, but before it could say so. The queue gives the job out again.
func TestTransferTwicePaysOnce(t *testing.T) {
	t.Parallel()
	ledger := ledgerStart(t, 100)
	transfer := ledgerHandlers(ledger.url, ledger.key, "")["ledger.transfer"]
	for attempt := 1; attempt <= 2; attempt++ {
		if err := transfer(t.Context(), leasedJob{ID: "job-1", Payload: ledger.pay(30), Attempt: attempt}); err != nil {
			t.Fatal(err)
		}
	}
	if got := ledger.received(t); got != 30.0 {
		t.Errorf("received %v, want 30", got)
	}
}

// ANCHOR_END: pays_once

// ANCHOR: pays_twice

// This test passes when the bug is there. A key that is new for every attempt is as bad as no key:
// the ledger can't know that it has seen this job before.
func TestWithoutKeyPaysTwice(t *testing.T) {
	t.Parallel()
	ledger := ledgerStart(t, 100)
	transfer := ledgerHandlers(ledger.url, ledger.key, "")["ledger.transfer"]
	for attempt := 1; attempt <= 2; attempt++ {
		if err := transfer(t.Context(), leasedJob{ID: rand.Text(), Payload: ledger.pay(30), Attempt: attempt}); err != nil {
			t.Fatal(err)
		}
	}
	if got := ledger.received(t); got != 60.0 {
		t.Errorf("received %v, want 60: 30 too much", got)
	}
}

// ANCHOR_END: pays_twice

func TestBadTransferPayload(t *testing.T) {
	t.Parallel()
	ledger := ledgerStart(t, 100)
	transfer := ledgerHandlers(ledger.url, ledger.key, "")["ledger.transfer"]
	err := transfer(t.Context(), leasedJob{ID: "job-1", Payload: json.RawMessage(`{"amuont": 30}`)})
	var p *problem
	if perm := (permanent{}); !errors.As(err, &perm) || !errors.As(err, &p) || p.Status != 400 || p.Code != "bad_json" {
		t.Errorf("got %v, want the ledger's 400, for good", err)
	}
}

// ANCHOR: key_outlives_job

// If the ledger forgot a key while its job could still run, the job would pay twice.
func TestKeyOutlivesJob(t *testing.T) {
	source, err := os.ReadFile("../api/cleanup.go")
	if err != nil || !strings.Contains(string(source), "days < 30") {
		t.Fatalf("the ledger should refuse to forget keys younger than 30 days: %v", err)
	}
	// 20 days is the limit for handing a job out, however often it was retried or run again. The other
	// 10 are for the attempt itself, and for clocks that disagree.
	if rerunDays > retireDays || retireDays > 20 {
		t.Errorf("a job can be run again for %d days and is handed out for %d: too close to 30", rerunDays, retireDays)
	}
}

// ANCHOR_END: key_outlives_job
