package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"strings"
	"time"
)

const (
	devAddresses  = "127.0.0.1:8501,127.0.0.1:8502,127.0.0.1:8503" // as in dev.json
	longestAnswer = 8 << 20                                        // a list with all 10,000 copies is smaller
)

// ANCHOR: client

// client asks the nodes one after the other, and begins with the one that answered last. Not safe for concurrent use.
type client struct {
	addrs    []string
	password string
	limit    time.Duration // for one call. Each node gets its share, so that a frozen one leaves time for the others
	http     *http.Client
	at       int
}

// refusal is an answer that every node would give.
type refusal struct{ code, text string }

func (r refusal) Error() string { return r.text }

// call does one thing at the first node that can. maybe says that a node may have heard us without telling us that it did it. It can be
// true even if err is nil: the first node said nothing, and the second did it.
//
// If ctx ends, call asks no other node, but still waits for the one that it has just asked. Its answer is usually only
// milliseconds away, and without it, we wouldn't know what it did.
func (c *client) call(ctx context.Context, method, path, body string, answer any) (maybe bool, err error) {
	var failures []string
	for i := range c.addrs {
		if ctx.Err() != nil {
			failures = append(failures, "no time for the others")
			break
		}
		at := (c.at + i) % len(c.addrs)
		heard, err := c.ask(context.WithoutCancel(ctx), c.addrs[at], method, path, body, answer)
		var no refusal
		if err == nil || errors.Is(err, errNotListed) || errors.As(err, &no) {
			c.at = at
			return maybe, err
		}
		maybe = maybe || heard
		failures = append(failures, c.addrs[at]+": "+err.Error())
	}
	return maybe, fmt.Errorf("no node could do it. Do they run, and is REGISTRY_ADDRESSES right? %s", strings.Join(failures, "; "))
}

// ANCHOR_END: client

// ask asks one node. If it fails, heard says whether the node may still have done it.
func (c *client) ask(ctx context.Context, addr, method, path, body string, answer any) (heard bool, err error) {
	share := c.limit / time.Duration(len(c.addrs))
	ctx, cancel := context.WithTimeout(ctx, share)
	defer cancel()
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { heard = true }})
	req, err := http.NewRequestWithContext(ctx, method, "http://"+addr+path, strings.NewReader(body))
	if err != nil {
		return false, err
	}
	if c.password != "" {
		req.Header.Set("Authorization", "Bearer "+c.password)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		var op *net.OpError
		switch {
		case ctx.Err() != nil:
			err = fmt.Errorf("no answer within %v", share)
		case errors.As(err, &op):
			err = op.Err // without our own port, which is another one each time
		}
		return heard, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, longestAnswer))
	if err != nil {
		return true, errors.New("the answer broke off")
	}
	if answer == nil && resp.StatusCode == http.StatusNoContent {
		return true, nil
	}
	if answer != nil && resp.StatusCode == http.StatusOK {
		if err := json.Unmarshal(raw, answer); err != nil {
			return true, fmt.Errorf("not an answer of a registry: %w", err)
		}
		return true, nil
	}
	return readProblem(resp.StatusCode, raw)
}

// readProblem goes by the code in the answer. The status alone could come from any program that happens to listen there.
func readProblem(status int, raw []byte) (heard bool, err error) {
	var p problem
	json.Unmarshal(raw, &p) // if it isn't JSON, there's no code
	switch p.Code {
	case "not_listed":
		return true, errNotListed
	case "unauthorized":
		return false, refusal{p.Code, p.Detail + ". Set REGISTRY_WRITE_PASSWORD, or for find and status REGISTRY_READ_PASSWORD, as the nodes have it"}
	case "bad_request", "full":
		return false, refusal{p.Code, p.Detail}
	case "no_leader":
		return false, errors.New(p.Detail)
	case "maybe":
		return true, errors.New(p.Detail)
	}
	return true, fmt.Errorf("not an answer of a registry (status %d)", status)
}

// newClient reads where the nodes are from the environment.
func newClient(password string) (*client, error) {
	list := os.Getenv("REGISTRY_ADDRESSES")
	if list == "" {
		list = devAddresses
	}
	var addrs []string
	for _, addr := range strings.Split(list, ",") {
		addr = strings.TrimSpace(addr)
		if host, port, err := net.SplitHostPort(addr); err != nil || host == "" || port == "" {
			return nil, fmt.Errorf("REGISTRY_ADDRESSES must look like %s, but it has %q", devAddresses, addr)
		}
		addrs = append(addrs, addr)
	}
	return clientFor(addrs, password), nil
}

func clientFor(addrs []string, password string) *client {
	return &client{addrs: addrs, password: password, limit: 5 * time.Second, http: &http.Client{
		Transport:     &http.Transport{IdleConnTimeout: time.Minute}, // and no proxy, which would see the password
		CheckRedirect: noRedirects,
	}}
}

// noRedirects: whoever answers at a node's address could otherwise send us, and our password, to another path or port.
func noRedirects(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func copyPath(name, id string) string { return "/v1/services/" + name + "/copies/" + id }

func (c *client) register(ctx context.Context, name, id, url string) (maybe bool, err error) {
	body, err := json.Marshal(map[string]string{"url": url})
	if err != nil {
		return false, err
	}
	return c.call(ctx, http.MethodPut, copyPath(name, id), string(body), nil)
}

func (c *client) report(ctx context.Context, name, id string) error {
	_, err := c.call(ctx, http.MethodPost, copyPath(name, id)+"/alive", "", nil)
	return err
}

func (c *client) signOff(ctx context.Context, name, id string) error {
	_, err := c.call(ctx, http.MethodDelete, copyPath(name, id), "", nil)
	return err
}
