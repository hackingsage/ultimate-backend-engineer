package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"time"
)

// forwarder sends requests to the copies of a service, and keeps connections to them open for the next request.
type forwarder struct{ transport *http.Transport }

func newForwarder(connect time.Duration) *forwarder {
	return &forwarder{&http.Transport{
		DialContext:         (&net.Dialer{Timeout: connect}).DialContext,
		Proxy:               sendOnce,
		DisableCompression:  true,             // otherwise it asks for gzip itself, and unpacks the answer
		MaxIdleConnsPerHost: 100,              // the default, 2, makes a busy gateway open a new connection for most requests
		IdleConnTimeout:     30 * time.Second, // less than the 60 s of the ledger, so that we are the ones who hang up
	}}
}

// ANCHOR: send_once

// connectedKey finds, in a request's context, the *bool that says whether this try has had a connection.
type connectedKey struct{}

// sendOnce stops Go's transport from sending a request twice. It does that by itself when a connection that it has used
// before breaks, for a GET and for anything with an Idempotency-Key, and our retry budget would never hear of it.
// There is no setting for this. But before each sending, the transport asks which proxy to use, and the answer can be an error.
func sendOnce(r *http.Request) (*url.URL, error) {
	if connected, ok := r.Context().Value(connectedKey{}).(*bool); ok && *connected {
		return nil, errors.New("the connection broke before the answer came")
	}
	return nil, nil // no proxy
}

// ANCHOR_END: send_once

// ANCHOR: try

// firstPart is how much of an answer we hold before the client gets any of it. Until then, another copy can still take over.
const firstPart = 64 << 10

// try sends the request in, with this body, to one copy of the service. It may take up to limit until the first part of the
// answer is here. The rest is bounded by ctx only.
//
// arrived is false only if the copy can't have seen the request, so that even a payment may be sent again.
func (f *forwarder) try(ctx context.Context, target *url.URL, in *http.Request, body []byte, requestID string, limit time.Duration) (a *answer, arrived bool, err error) {
	tryCtx, cancel := context.WithCancel(ctx)
	timer := time.AfterFunc(limit, cancel) // not context.WithTimeout, because that can't be stopped once the answer is coming

	// GotConn is called before the first byte is written, and by this goroutine, so there's no moment at which the request is
	// on its way and arrived is still false. Whether the bytes then got there, nobody can tell from here: an error when
	// writing doesn't mean that nothing was read.
	trace := &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { arrived = true }}
	tryCtx = context.WithValue(httptrace.WithClientTrace(tryCtx, trace), connectedKey{}, &arrived)

	a, err = f.roundTrip(outgoing(tryCtx, target, in, body, requestID))
	inTime := timer.Stop()
	if err == nil && inTime {
		a.cancel = cancel
		return a, arrived, nil
	}

	if a != nil {
		a.body.Close()
	}
	cancel()
	if ctx.Err() != nil {
		err = ctx.Err() // the client hung up, or all its time is gone
	} else if !inTime {
		err = fmt.Errorf("no answer within %v: %w", limit, context.DeadlineExceeded)
	}
	return nil, arrived, err
}

// roundTrip returns once the first part of the answer is here. The transport, unlike http.Client, doesn't follow redirects.
func (f *forwarder) roundTrip(out *http.Request) (*answer, error) {
	resp, err := f.transport.RoundTrip(out)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 {
		// 101 turns the connection into something else, which we never asked for. Don't read from it: it has no end, and not
		// even the context stops that.
		resp.Body.Close()
		return nil, fmt.Errorf("unexpected status %d", resp.StatusCode)
	}
	// shortcut: an HTTP/1.0 copy may send neither a length nor chunks, and then a lost connection looks like the end. Refuse
	// such answers (ContentLength is -1 and TransferEncoding is empty) if there's ever a copy that isn't written in Go.
	// Not io.ReadFull: its error for "shorter than 64 KiB" is the same one that the body returns when the copy breaks off.
	start, err := io.ReadAll(io.LimitReader(resp.Body, firstPart))
	if err != nil {
		resp.Body.Close()
		return nil, err
	}
	cleanHeaders(resp.Header)
	return &answer{status: resp.StatusCode, header: resp.Header, start: start, body: resp.Body}, nil
}

// ANCHOR_END: try

// ANCHOR: outgoing

// outgoing builds the request that the copy gets. in stays as it is, because it may be needed for another try.
func outgoing(ctx context.Context, target *url.URL, in *http.Request, body []byte, requestID string) *http.Request {
	h := in.Header.Clone()
	cleanHeaders(h)
	h.Del("Expect") // "may I send the body?" was between the client and us, and we have the body
	for name := range h {
		if name == "Forwarded" || name == "X-Real-Ip" || strings.HasPrefix(name, "X-Forwarded-") {
			delete(h, name) // anybody can write anything there
		}
	}
	// After the cleaning: a client could have named these in its Connection header, to make us remove them.
	client, _, _ := net.SplitHostPort(in.RemoteAddr)
	h.Set("X-Forwarded-For", client)
	h.Set("X-Forwarded-Host", in.Host)
	h.Set("X-Forwarded-Proto", "http")
	if in.TLS != nil {
		h.Set("X-Forwarded-Proto", "https")
	}
	h.Set("X-Request-ID", requestID)
	if _, ok := h["User-Agent"]; !ok {
		h.Set("User-Agent", "") // otherwise Go adds its own
	}

	u := &url.URL{Scheme: target.Scheme, Host: target.Host, Path: in.URL.Path,
		RawPath:  in.URL.RawPath, // the path as it was sent, where %2F is still different from a slash
		RawQuery: in.URL.RawQuery, ForceQuery: in.URL.ForceQuery}
	out := &http.Request{Method: in.Method, URL: u, Header: h, ContentLength: int64(len(body))}
	if len(body) > 0 { // with an empty body that isn't nil, Go doesn't know the length
		out.Body = io.NopCloser(bytes.NewReader(body))
	}
	return out.WithContext(ctx)
}

// ANCHOR_END: outgoing

// ANCHOR: clean_headers

// cleanHeaders removes the headers that are about one connection only, and not about the request or answer that it carries.
func cleanHeaders(h http.Header) {
	for _, line := range h["Connection"] {
		for name := range strings.SplitSeq(line, ",") {
			h.Del(strings.TrimSpace(name))
		}
	}
	for _, name := range []string{"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization",
		"Te", "Trailer", "Transfer-Encoding", "Upgrade"} {
		h.Del(name)
	}
}

// ANCHOR_END: clean_headers

// ANCHOR: send

// answer is what a copy answered. Its first part is in memory, and the rest is still coming.
// Call send or close, or the connection to the copy is never free again.
type answer struct {
	status int
	header http.Header
	start  []byte
	body   io.ReadCloser // what comes after start
	cancel context.CancelFunc
}

// send passes the answer on. After an error the client may have got half of it, under a status that says all is well.
// The caller must then break the client's connection, with panic(http.ErrAbortHandler). Simply returning would end the
// answer properly, and the half would look like the whole.
func (a *answer) send(w http.ResponseWriter) error {
	defer a.close()
	maps.Copy(w.Header(), a.header)
	if _, ok := a.header["Content-Type"]; !ok {
		w.Header()["Content-Type"] = nil // otherwise Go guesses one
	}
	w.WriteHeader(a.status)
	if len(a.start) > 0 { // over HTTP/2, even writing nothing is an error if the status is 204 or 304
		if _, err := w.Write(a.start); err != nil {
			return err
		}
	}
	if len(a.start) < firstPart {
		return nil // that was all
	}
	out := http.NewResponseController(w)
	buf := make([]byte, 32<<10)
	for {
		out.Flush() // if the client is gone, the next Write says so
		n, err := a.body.Read(buf)
		if _, err := w.Write(buf[:n]); err != nil {
			return err
		}
		if err == io.EOF {
			return nil
		} else if err != nil {
			return err
		}
	}
}

func (a *answer) close() {
	a.body.Close()
	a.cancel()
}

// ANCHOR_END: send
