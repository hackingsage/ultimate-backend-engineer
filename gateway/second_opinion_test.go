package main

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// secondCase is one random request, as the bytes that the client sends, and how the copy answers it.
type secondCase struct {
	method string
	raw    string
	answer secondAnswer
	pieces int // how often the copy flushes while it sends the body
}

// secondArrived is what the copy saw of a request.
type secondArrived struct {
	method, uri, host, body string
	length                  int64
	encoding                []string
	header                  http.Header
}

type secondAnswer struct {
	status int
	header http.Header
	body   string
}

// TestSecondOpinion sends the same random requests through our code and through Go's own reverse proxy, to the same copy.
// What arrives, and what comes back, must be the same.
func TestSecondOpinion(t *testing.T) {
	t.Parallel()
	seed := uint64(time.Now().UnixNano())
	rnd := rand.New(rand.NewPCG(seed, 0))

	var mu sync.Mutex // guards the next two
	var current secondCase
	var arrived []secondArrived
	target := tryCopy(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		arrived = append(arrived, secondArrived{r.Method, r.RequestURI, r.Host, string(body), r.ContentLength, r.TransferEncoding, r.Header})
		c := current
		mu.Unlock()
		maps.Copy(w.Header(), c.answer.header)
		w.WriteHeader(c.answer.status)
		rest := c.answer.body
		for range c.pieces {
			half := len(rest) / 2
			io.WriteString(w, rest[:half])
			w.(http.Flusher).Flush()
			rest = rest[half:]
		}
		io.WriteString(w, rest)
	})

	ours := httptest.NewServer(tryGateway(tryForwarder(t), target, tryLong))
	defer ours.Close()
	proxy := &httputil.ReverseProxy{
		Transport: &http.Transport{DisableCompression: true},
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(target)
			r.SetXForwarded()
			r.Out.Header.Set("X-Request-ID", "id-1")
			// On purpose, ours passes the query on as it came. ReverseProxy drops what Go can't parse, such as a;b.
			r.Out.URL.RawQuery = r.In.URL.RawQuery
			// On purpose, ours also drops these. ReverseProxy passes on "TE: trailers", Expect, and the wish to switch protocols.
			// All the forwarding headers but the best-known ones, it leaves to its user.
			for _, name := range []string{"Te", "Expect", "Connection", "Upgrade", "X-Forwarded-Port", "X-Forwarded-Prefix", "X-Real-Ip"} {
				r.Out.Header.Del(name)
			}
		},
	}
	theirs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// On purpose, ours holds the body in memory, so it knows the length even if the client sent it in chunks.
		body, _ := io.ReadAll(r.Body)
		r.Body, r.ContentLength, r.TransferEncoding = io.NopCloser(bytes.NewReader(body)), int64(len(body)), nil
		proxy.ServeHTTP(w, r)
	}))
	defer theirs.Close()

	for i := range 250 {
		c := secondRandom(rnd)
		where := fmt.Sprintf("seed %d, request %d: %.1000q", seed, i, c.raw)
		mu.Lock()
		current, arrived = c, nil
		mu.Unlock()
		got, err := secondSend(ours.Listener.Addr().String(), c)
		if err != nil {
			t.Fatalf("%s\nours: %v", where, err)
		}
		want, err := secondSend(theirs.Listener.Addr().String(), c)
		if err != nil {
			t.Fatalf("%s\ntheirs: %v", where, err)
		}
		// On purpose, ours doesn't let Go's server guess a Content-Type that the copy didn't send. (The copy here is Go's
		// server too, and guesses first, unless there is a Content-Encoding.)
		if got.header["Content-Type"] == nil {
			want.header.Del("Content-Type")
		}
		// On purpose, ours waits for the first part of an answer. So it has a short one completely before the client gets
		// anything, and Go's server can add the length, even if the copy sent the answer in pieces.
		if c.answer.header["Content-Length"] == nil {
			got.header.Del("Content-Length")
			want.header.Del("Content-Length")
		}
		mu.Lock()
		if len(arrived) != 2 {
			t.Fatalf("%s\nthe copy received %d requests", where, len(arrived))
		}
		if !reflect.DeepEqual(arrived[0], arrived[1]) {
			t.Fatalf("%s\narrived through ours:   %.1000q\narrived through theirs: %.1000q", where, fmt.Sprint(arrived[0]), fmt.Sprint(arrived[1]))
		}
		mu.Unlock()
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s\nback through ours:   %.1000q\nback through theirs: %.1000q", where, fmt.Sprint(got), fmt.Sprint(want))
		}
		if got.status != c.answer.status || c.method != "HEAD" && got.body != c.answer.body {
			t.Fatalf("%s\nboth changed the answer: status %d, %d bytes", where, got.status, len(got.body))
		}
	}
}

// secondSend writes the request exactly as it is. A proper client would tidy it up first.
func secondSend(address string, c secondCase) (a secondAnswer, err error) {
	conn, err := net.Dial("tcp", address)
	if err != nil {
		return a, err
	}
	defer conn.Close()
	conn.(*net.TCPConn).SetLinger(0) // or every closed connection keeps its port for minutes, and many runs use them all up
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(conn, c.raw); err != nil {
		return a, err
	}
	for r := bufio.NewReader(conn); ; {
		resp, err := http.ReadResponse(r, &http.Request{Method: c.method})
		if err != nil {
			return a, err
		}
		if resp.StatusCode == http.StatusContinue { // the real answer is still to come
			continue
		}
		body, err := io.ReadAll(resp.Body)
		return secondAnswer{resp.StatusCode, resp.Header, string(body)}, err
	}
}

func secondRandom(rnd *rand.Rand) secondCase {
	pick := func(from ...string) string { return from[rnd.IntN(len(from))] }
	// some returns up to max of them in a row.
	some := func(max int, from ...string) string {
		var s strings.Builder
		for range rnd.IntN(max + 1) {
			s.WriteString(pick(from...))
		}
		return s.String()
	}
	bytesOf := func(lengths ...int) string {
		b := make([]byte, lengths[rnd.IntN(len(lengths))])
		for i := range b {
			b[i] = byte(rnd.Uint32())
		}
		return string(b)
	}

	var c secondCase
	c.method = pick("GET", "GET", "HEAD", "POST", "POST", "PUT", "PATCH", "DELETE", "OPTIONS", "TRACE", "PROPFIND", "get", "X-ODD")
	uri := "/" + some(8, "/", "//", ".", "..", "/../", "/./", "%2F", "%2f", "%2E%2e", "%20", "%C3%A9", "%00", "%25", "%3F", "%7e", "~",
		"a", "Bc", ";v=1", ":", "@", "+", "&=", "*", "!$'()", ",")
	if rnd.IntN(2) == 0 {
		uri += "?" + some(6, "a=1", "&", "&&", ";", "b=%zz", "%", "=", "?", "/", "c=%26", "d=x+y", "\"<>", "[]", "#")
	}
	raw := fmt.Sprintf("%s %s HTTP/1.1\r\nHost: %s\r\n", c.method, uri, pick("bank.example", "bank.example:8000", "[::1]:80", "127.0.0.1"))
	raw += some(10, "Accept: */*\r\n", "accept-encoding: gzip, br\r\n", "Accept-Encoding: identity\r\n", "User-Agent: odd/1.0\r\n",
		"User-Agent:\r\n", "Cookie: a=1\r\n", "Cookie: b=2; c=3\r\n", "X-Empty:\r\n", "X-Space:   a  b \t\r\n", "X-Same: 1\r\n",
		"x-same: 2\r\n", "X-Same: 1, 2\r\n", "X-Latin: caf\xe9\r\n", "X-Utf8: é\r\n", "X_Under_Score: 1\r\n",
		"!#$%&'*+-.^_`|~: odd name\r\n", "X-Long: "+strings.Repeat("y", 5000)+"\r\n", "Connection: close\r\n",
		"Connection: keep-alive, X-Same\r\n", "connection: ,, x-private ,\r\n", "Connection: X-Request-Id, X-Forwarded-For\r\n",
		"X-Private: 1\r\n", "Keep-Alive: timeout=5\r\n", "Proxy-Connection: keep-alive\r\n", "Proxy-Authorization: Basic eA==\r\n",
		"Proxy-Authenticate: x\r\n", "TE: trailers\r\n", "TE: gzip\r\n", "Connection: Upgrade\r\nUpgrade: websocket\r\n",
		"Upgrade: h2c\r\n", "Expect: 100-continue\r\n", "Forwarded: for=1.2.3.4\r\n", "X-Forwarded-For: 1.2.3.4, 5.6.7.8\r\n",
		"X-Forwarded-Host: evil\r\n", "X-Forwarded-Proto: gopher\r\n", "X-Forwarded-Port: 1\r\n", "x-forwarded-prefix: /x\r\n",
		"X-Real-IP: 1.2.3.4\r\n", "X-Request-ID: theirs\r\n", "Idempotency-Key: k\r\n", "Authorization: Bearer x\r\n",
		"Range: bytes=0-1\r\n", "Content-Type: application/json\r\n", "Referer: http://x/?y\r\n")
	body := bytesOf(0, 1, 100, 5000, 60_000)
	switch rnd.IntN(3) {
	case 0: // no body, and no word about it
		raw += "\r\n"
	case 1:
		raw += fmt.Sprintf("Content-Length: %d\r\n\r\n%s", len(body), body)
	case 2:
		raw += "Transfer-Encoding: chunked\r\n\r\n"
		if body != "" {
			raw += fmt.Sprintf("%x;odd=1\r\n%s\r\n", len(body), body)
		}
		raw += "0\r\n\r\n"
	}
	c.raw = raw

	statuses := []int{200, 200, 200, 201, 204, 206, 299, 301, 304, 307, 400, 404, 418, 429, 500, 502, 503, 599, 777, 999}
	c.answer.status = statuses[rnd.IntN(len(statuses))]
	h := http.Header{"Date": {"Mon, 21 Dec 2026 00:00:00 GMT"}} // or the two would differ when a second passes between them
	for range rnd.IntN(8) {
		line := strings.SplitN(pick("Set-Cookie:a=1", "Set-Cookie:b=2; Path=/", "Content-Type:text/odd", "Content-Encoding:gzip",
			"Location://else/%2F?a;b", "Etag:\"x\"", "Retry-After:3", "X-Empty:", "X-Latin:caf\xe9", "X-Private:1", "Connection:X-Private, Nothing",
			"Connection:close", "Keep-Alive:timeout=5", "Proxy-Authenticate:x", "Upgrade:h2c", "Www-Authenticate:Bearer",
			"X-Forwarded-For:1.2.3.4", "X-Request-Id:id-1", "Server:odd"), ":", 2)
		h.Add(line[0], line[1])
	}
	if c.answer.status != 204 && c.answer.status != 304 { // those two have no body
		c.answer.body = bytesOf(0, 1, 3000, firstPart-1, firstPart, firstPart+1, 200_000)
		c.pieces = rnd.IntN(4)
		if rnd.IntN(2) == 0 {
			h.Set("Content-Length", strconv.Itoa(len(c.answer.body)))
		}
	}
	c.answer.header = h
	return c
}
