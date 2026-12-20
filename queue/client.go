package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// client speaks to the queue service. One client has one token, so it is either a producer or a worker.
type client struct {
	url, token string
}

func newClient(url, token string) *client { return &client{url, token} }

// newJob is what a producer sends. The queue has defaults for the fields that are left out.
type newJob struct {
	Queue       string          `json:"queue"`
	Kind        string          `json:"kind"`
	Payload     json.RawMessage `json:"payload"`
	RunAt       *time.Time      `json:"run_at,omitempty"`
	MaxAttempts int             `json:"max_attempts,omitempty"`
	UniqueKey   string          `json:"unique_key,omitempty"`
}

var errLeaseLost = fail(http.StatusConflict, "lease_lost", "this lease has ended, and the job may have been given to another worker")

const callTimeout = 10 * time.Second

func (c *client) add(ctx context.Context, n newJob) (j job, err error) {
	err = c.post(ctx, callTimeout, "/v1/jobs", n, &j)
	return j, err
}

// lease asks for up to max jobs. If there are none, the queue waits that long for one before it answers.
func (c *client) lease(ctx context.Context, queue, worker string, max int, wait time.Duration) ([]lease, error) {
	var out struct{ Leases []lease }
	err := c.post(ctx, wait+callTimeout, "/v1/leases",
		map[string]any{"queue": queue, "worker": worker, "max": max, "wait_seconds": int(wait.Seconds())}, &out)
	return out.Leases, err
}

// renew returns how long the lease lasts, counted from when the queue handled the request.
func (c *client) renew(ctx context.Context, token string) (time.Duration, error) {
	var out struct {
		LeaseSeconds int `json:"lease_seconds"`
	}
	err := c.post(ctx, callTimeout, "/v1/leases/"+token+"/renew", struct{}{}, &out)
	return time.Duration(out.LeaseSeconds) * time.Second, err
}

func (c *client) complete(ctx context.Context, token string) error {
	return c.post(ctx, callTimeout, "/v1/leases/"+token+"/complete", struct{}{}, nil)
}

func (c *client) fail(ctx context.Context, token, text string, forGood bool) error {
	// The queue refuses broken text and large bodies. An odd error message must not make the failure unreportable.
	text = strings.ToValidUTF8(text[:min(len(text), 2000)], "?")
	text = strings.NewReplacer("\x00", "?", "\uFFFD", "?").Replace(text)
	return c.post(ctx, callTimeout, "/v1/leases/"+token+"/fail", map[string]any{"error": text, "for_good": forGood}, nil)
}

func (c *client) post(ctx context.Context, timeout time.Duration, path string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, "POST", c.url+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	err = call(r, c.token, out)
	var p *problem
	if errors.As(err, &p) && p.Code == "lease_lost" {
		return errLeaseLost
	}
	return err
}

// ANCHOR: call
var httpClient = newHTTPClient()

func newHTTPClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConnsPerHost = 100 // the default, 2, makes a busy worker open a new connection for most requests
	return &http.Client{
		Transport: transport,
		// Following a redirect can turn a POST into a GET, and the GET's 200 would look as if the POST had worked.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// call sends r and decodes the answer into out, unless out is nil. Any status but 200 and 201 becomes a *problem.
func call(r *http.Request, token string, out any) error {
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("Content-Type", "application/json")
	resp, err := httpClient.Do(r)
	if err != nil {
		var u *url.Error
		if errors.As(err, &u) {
			return u.Err // without the URL, which can contain a lease's token
		}
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		var p problem
		if json.Unmarshal(body, &p) != nil || p.Code == "" { // from something in between, like a proxy
			p = problem{Code: "unexpected_answer", Detail: resp.Status}
		}
		p.Status = resp.StatusCode
		return &p
	}
	if out == nil {
		return nil // the status has said it all, even if the body got lost
	}
	if err != nil {
		return err
	}
	return json.Unmarshal(body, out)
}

// temporary reports whether sending the same request again later could work. A 4xx says the request itself is wrong,
// except for 429, "too many requests". Without an answer we can't know, so we try again.
func temporary(err error) bool {
	var p *problem
	return !errors.As(err, &p) || p.Status < 400 || p.Status >= 500 || p.Status == http.StatusTooManyRequests
}

// ANCHOR_END: call
