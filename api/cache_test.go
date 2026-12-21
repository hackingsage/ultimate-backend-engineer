package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// This file and cache.go exist twice, in api/ and in gateway/, because the projects share no code. A test in gateway/
// makes sure that they stay equal.

// fakeCache is a cache of one node. It does what the real one promises, unless a test tells it to misbehave.
type fakeCache struct {
	addr, password string
	before         func(args []string) (raw string) // may wait. What it returns is sent instead of an answer.
	after          func(args []string)              // the answer is ready, but not on its way yet

	mu    sync.Mutex
	ln    net.Listener
	conns map[net.Conn]bool
	down  bool
	data  map[string]fakeValue
	full  map[string]time.Time // for TAKE: when each bucket will be full again
	log   [][]string           // all commands so far
	made  atomic.Int64         // connections so far
}

type fakeValue struct {
	text string
	dies time.Time
}

func newFakeCache(t *testing.T) *fakeCache {
	t.Helper()
	f := &fakeCache{addr: "127.0.0.1:0", conns: map[net.Conn]bool{}, data: map[string]fakeValue{}, full: map[string]time.Time{}}
	f.start(t)
	t.Cleanup(f.stop)
	return f
}

func (f *fakeCache) start(t *testing.T) {
	t.Helper()
	ln, err := net.Listen("tcp", f.addr)
	if err != nil {
		t.Fatal(err)
	}
	f.ln, f.addr = ln, ln.Addr().String()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			f.made.Add(1)
			f.mu.Lock()
			if f.down {
				conn.Close()
			} else {
				f.conns[conn] = true
				go f.serve(conn)
			}
			f.mu.Unlock()
		}
	}()
}

func (f *fakeCache) stop() {
	f.ln.Close()
	f.setDown(true)
}

// setDown breaks all connections, and new ones too. The port stays ours, or another program could take it before we're
// back.
func (f *fakeCache) setDown(down bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.down = down
	for conn := range f.conns {
		conn.Close()
	}
	clear(f.conns)
}

// misbehave changes the hooks while the cache is running.
func (f *fakeCache) misbehave(before func([]string) string, after func([]string)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.before, f.after = before, after
}

func (f *fakeCache) serve(conn net.Conn) {
	defer conn.Close()
	r := bufio.NewReader(conn)
	authed := false
	for {
		args, err := readFakeCommand(r)
		if err != nil {
			return
		}
		f.mu.Lock()
		before, after := f.before, f.after
		f.log = append(f.log, args)
		f.mu.Unlock()
		raw := ""
		if before != nil {
			raw = before(args)
		}
		switch {
		case raw != "":
		case args[0] == "AUTH":
			authed = args[1] == f.password
			if raw = "+OK\r\n"; !authed {
				raw = "-WRONGPASS wrong password\r\n"
			}
		case f.password != "" && !authed:
			raw = "-NOAUTH Authentication required.\r\n"
		default:
			raw = f.run(args)
		}
		if after != nil {
			after(args)
		}
		if _, err := io.WriteString(conn, raw); err != nil {
			return
		}
	}
}

func readFakeCommand(r *bufio.Reader) (args []string, err error) {
	number := func() (int, error) {
		line, err := r.ReadString('\n')
		if err != nil {
			return 0, err
		}
		return strconv.Atoi(strings.TrimSuffix(line[1:], "\r\n"))
	}
	n, err := number()
	if err != nil {
		return nil, err
	}
	for range n {
		size, err := number()
		if err != nil {
			return nil, err
		}
		arg := make([]byte, size+2)
		if _, err := io.ReadFull(r, arg); err != nil {
			return nil, err
		}
		args = append(args, string(arg[:size]))
	}
	return args, nil
}

func (f *fakeCache) run(args []string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := time.Now()
	old, exists := f.data[args[1]]
	exists = exists && now.Before(old.dies)
	switch args[0] {
	case "GET":
		if !exists {
			return "$-1\r\n"
		}
		return fmt.Sprintf("$%d\r\n%s\r\n", len(old.text), old.text)
	case "SET": // SET key value PX ms [NX]
		ms, err := strconv.Atoi(args[4])
		if args[3] != "PX" || err != nil || ms <= 0 {
			return "-ERR syntax error\r\n"
		}
		if exists && slices.Contains(args[5:], "NX") {
			return "$-1\r\n"
		}
		f.data[args[1]] = fakeValue{args[2], now.Add(time.Duration(ms) * time.Millisecond)}
		return "+OK\r\n"
	case "DEL":
		delete(f.data, args[1])
		return ":1\r\n"
	case "TAKE": // TAKE key per_minute burst
		perMinute, err1 := strconv.ParseFloat(args[2], 64)
		burst, err2 := strconv.Atoi(args[3])
		if err := errors.Join(err1, err2); err != nil {
			return "-ERR " + err.Error() + "\r\n"
		}
		perToken := time.Duration(float64(time.Minute) / perMinute)
		fullAt := f.full[args[1]]
		if fullAt.Before(now) {
			fullAt = now
		}
		fullAt = fullAt.Add(perToken)
		if wait := fullAt.Sub(now) - time.Duration(burst)*perToken; wait > 0 {
			return fmt.Sprintf("*2\r\n:0\r\n:%d\r\n", int(math.Ceil(wait.Seconds()*1000)))
		}
		f.full[args[1]] = fullAt
		return "*2\r\n:1\r\n:0\r\n"
	}
	return "-ERR unknown command\r\n"
}

// commands returns the ones with this name, in order.
func (f *fakeCache) commands(name string) (found [][]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, args := range f.log {
		if args[0] == name {
			found = append(found, args)
		}
	}
	return found
}

func waitForever([]string) string { select {} }

func answers(raw string) func([]string) string {
	return func([]string) string { return raw }
}

// sickCaches are the ways in which a cache can fail its users. Each returns an address.
func sickCaches(t *testing.T) map[string]string {
	t.Helper()
	sick := map[string]string{}
	for name, before := range map[string]func([]string) string{
		"dead": nil, "frozen": waitForever, "junk": answers("HTTP/1.1 400 Bad Request\r\n\r\n"), "error": answers("-NOLEADER nobody has this key\r\n"),
	} {
		f := newFakeCache(t)
		f.misbehave(before, nil)
		if name == "dead" {
			f.stop()
		}
		sick[name] = f.addr
	}
	return sick
}

func testCache(password string, addrs ...string) *cache {
	return newCache(addrs, password, slog.New(slog.DiscardHandler))
}

// patient gives a cache so much time that a busy machine can't spoil a test which isn't about time.
func patient(c *cache) *cache {
	c.timeout = 10 * time.Second
	return c
}

func (c *cache) askNow(commands ...[]string) ([]any, error) {
	return c.do(time.Now().Add(c.timeout), commands...)
}

func cacheWant(t *testing.T, c *cache, want string, commands ...[]string) {
	t.Helper()
	got, err := c.askNow(commands...)
	if text := fmt.Sprintf("%v %v", got, err); text != want {
		t.Errorf("%v: got %s, want %s", commands, text, want)
	}
}

func TestCachePipeline(t *testing.T) {
	t.Parallel()
	f := newFakeCache(t)
	f.password = "secret"
	c := patient(testCache("secret", f.addr))
	odd := "line\r\nbreak \x00 and \xff"
	cacheWant(t, c, "[<nil> OK <nil> "+odd+" [1 0]] <nil>", []string{"GET", "k"}, []string{"SET", "k", odd, "PX", "60000"},
		[]string{"SET", "k", "other", "PX", "60000", "NX"}, []string{"GET", "k"}, []string{"TAKE", "b", "0.5", "1"})
	cacheWant(t, c, "[OK ] <nil>", []string{"SET", "empty", "", "PX", "60000"}, []string{"GET", "empty"})
	if n := f.made.Load(); n != 1 {
		t.Errorf("%d connections, want 1", n)
	}
	if n := len(f.commands("AUTH")); n != 1 {
		t.Errorf("%d logins, want 1", n)
	}
}

// ANCHOR: late_answer

// The answer to the first question arrives when we've stopped waiting for it. The second question must not get it.
func TestCacheLateAnswer(t *testing.T) {
	t.Parallel()
	f := newFakeCache(t)
	f.misbehave(func(args []string) string {
		if args[1] == "slow" {
			time.Sleep(150 * time.Millisecond)
		}
		return "+the answer to " + args[1] + "\r\n"
	}, nil)
	c := patient(testCache("", f.addr))
	cacheWant(t, c, "[the answer to a] <nil>", []string{"GET", "a"}) // now there's a connection to reuse
	c.timeout, c.pause = 100*time.Millisecond, 0
	if got, err := c.askNow([]string{"GET", "slow"}); err == nil {
		t.Fatalf("got %v", got)
	}
	time.Sleep(100 * time.Millisecond) // by now it has arrived
	c.timeout = 10 * time.Second
	for _, key := range []string{"b", "c"} {
		cacheWant(t, c, "[the answer to "+key+"] <nil>", []string{"GET", key})
	}
}

// ANCHOR_END: late_answer

// The same danger without a timeout: an answer too many. The connection is out of step from then on.
func TestCacheAnswerTooMany(t *testing.T) {
	t.Parallel()
	f := newFakeCache(t)
	c := patient(testCache("", f.addr))
	c.pause = 0
	f.misbehave(answers(":1\r\n:2\r\n"), nil)
	if got, err := c.askNow([]string{"GET", "a"}); err == nil {
		t.Errorf("got %v", got)
	}
	f.misbehave(nil, nil)
	cacheWant(t, c, "[<nil>] <nil>", []string{"GET", "a"})
}

func TestCacheMovesOnAndStays(t *testing.T) {
	t.Parallel()
	a, b := newFakeCache(t), newFakeCache(t)
	a.misbehave(answers("+a\r\n"), nil)
	b.misbehave(answers("+b\r\n"), nil)
	c := patient(testCache("", a.addr, b.addr))
	ask := func(want string) {
		t.Helper()
		cacheWant(t, c, "["+want+"] <nil>", []string{"GET", "k"})
	}
	ask("a")
	ask("a")
	a.setDown(true)
	ask("b")
	a.setDown(false)
	ask("b") // it works, so there's no reason to go back
	b.setDown(true)
	ask("a")
	a.setDown(true)
	a.setDown(false)
	ask("a") // our connection is from before the restart, and that isn't a failure
}

// A frozen node must leave enough time to ask another one, within the same call.
func TestCacheFrozenNode(t *testing.T) {
	t.Parallel()
	frozen, healthy := newFakeCache(t), newFakeCache(t)
	frozen.misbehave(waitForever, nil)
	c := testCache("", frozen.addr, healthy.addr)
	c.timeout = 3 * time.Second
	start := time.Now()
	cacheWant(t, c, "[<nil>] <nil>", []string{"GET", "k"})
	if took := time.Since(start); took > 2900*time.Millisecond {
		t.Errorf("it took %v", took)
	}
}

func TestCacheTimeLimit(t *testing.T) {
	t.Parallel()
	sick := sickCaches(t)
	drip := newFakeCache(t) // a byte now and then: each wait is short, and together they'd last for ever
	drip.misbehave(nil, nil)
	sick["dripping"] = drip.addr
	drip.misbehave(func([]string) string {
		drip.mu.Lock()
		defer drip.mu.Unlock()
		for conn := range drip.conns {
			go func() {
				io.WriteString(conn, "+")
				for {
					if _, err := io.WriteString(conn, "x"); err != nil {
						return
					}
					time.Sleep(10 * time.Millisecond)
				}
			}()
		}
		return " "
	}, nil)
	for name, addr := range sick {
		if name == "error" { // that's an answer
			continue
		}
		best := time.Hour // of five, because a busy machine can make any single one slow
		for range 5 {
			start := time.Now()
			if got, err := testCache("", addr, addr, addr).askNow([]string{"GET", "k"}); err == nil {
				t.Errorf("%s: %v", name, got)
			}
			best = min(best, time.Since(start))
		}
		if best > cacheTimeout+50*time.Millisecond {
			t.Errorf("%s: gave up after %v", name, best)
		}
	}
}

// ANCHOR: one_second

func TestCacheRests(t *testing.T) {
	t.Parallel()
	f := newFakeCache(t)
	asked := make(chan bool)
	f.misbehave(func([]string) string { asked <- true; return waitForever(nil) }, nil)
	c := testCache("", f.addr)
	c.timeout, c.pause = 500*time.Millisecond, 2*time.Second
	tryMany := func(when string) {
		t.Helper()
		for range 100 {
			if _, err := c.askNow([]string{"GET", "k"}); !errors.Is(err, errResting) { // so it hasn't even tried
				t.Fatalf("%s: %v", when, err)
			}
		}
	}
	trial := func() chan error {
		result := make(chan error, 1)
		go func() { _, err := c.askNow([]string{"GET", "k"}); result <- err }()
		<-asked
		return result
	}
	if err := <-trial(); err == nil || errors.Is(err, errResting) {
		t.Fatal(err)
	}
	tryMany("after the failure")
	time.Sleep(c.pause)
	second := trial()
	tryMany("while one is finding out")
	if err := <-second; err == nil {
		t.Fatal("it's still frozen")
	}
	tryMany("after the second failure")

	f.misbehave(nil, nil)
	time.Sleep(c.pause)
	c.timeout = 10 * time.Second
	for range 10 {
		cacheWant(t, c, "[<nil>] <nil>", []string{"GET", "k"})
	}
}

// ANCHOR_END: one_second

// An error about one key says nothing about the cache as a whole.
func TestCacheErrorsAreAnswers(t *testing.T) {
	t.Parallel()
	f := newFakeCache(t)
	c := patient(testCache("", f.addr))
	cacheWant(t, c, "[ERR unknown command <nil>] <nil>", []string{"WHAT", "k"}, []string{"GET", "k"})
	replies, err := c.askNow([]string{"WHAT", "k"})
	if _, isError := replies[0].(cacheError); !isError || err != nil || f.made.Load() != 1 {
		t.Errorf("%#v %v after %d connections", replies, err, f.made.Load())
	}
}

func TestCachePassword(t *testing.T) {
	t.Parallel()
	f := newFakeCache(t)
	f.password = "secret"
	if got, err := patient(testCache("wrong", f.addr)).askNow([]string{"GET", "k"}); err == nil || !strings.Contains(err.Error(), "WRONGPASS") {
		t.Errorf("%v %v", got, err)
	}
}

func TestCacheReadsCarefully(t *testing.T) {
	t.Parallel()
	for raw, want := range map[string]string{
		"+OK\r\n": "OK", "+\r\n": "", ":-12\r\n": "-12", "$3\r\na\r\n\r\n": "a\r\n", "$0\r\n\r\n": "", "$-1\r\n": "<nil>",
		"*-1\r\n": "<nil>", "*0\r\n": "[]", "*2\r\n:1\r\n$1\r\nx\r\n": "[1 x]", "-ERR no\r\n": "ERR no",
		"": "error", "\r\n": "error", "OK\r\n": "error", "+OK": "error", "+OK\n": "error", ":1x\r\n": "error", ":\r\n": "error", ":99999999999999999999\r\n": "error",
		"$3\r\nabcd\r\n": "error", "$3\r\nab": "error", "$-2\r\n": "error", "$x\r\n": "error", "$2000000000\r\n": "error", "$65537\r\n" + strings.Repeat("x", 65537) + "\r\n": "error",
		"*2\r\n:1\r\n": "error", "*-2\r\n": "error", "*65\r\n" + strings.Repeat(":1\r\n", 65): "error", "*1\r\n*1\r\n:1\r\n": "error",
		"HTTP/1.1 400 Bad Request\r\n": "error", "+" + strings.Repeat("x", 100_000) + "\r\n": "error",
	} {
		got, err := readReply(bufio.NewReader(strings.NewReader(raw)))
		if text := fmt.Sprint(got); err != nil && want != "error" || err == nil && text != want {
			t.Errorf("%.40q: got %.40q, %v, want %q", raw, text, err, want)
		}
	}
}

// Many callers at once, and each must get its own answer, over a small number of connections.
func TestCacheManyAtOnce(t *testing.T) {
	t.Parallel()
	f := newFakeCache(t)
	f.misbehave(func(args []string) string {
		if args[0] == "GET" {
			return "+" + args[1] + "\r\n"
		}
		return ""
	}, nil)
	c := patient(testCache("", f.addr))
	var wg sync.WaitGroup
	for i := range 200 {
		wg.Go(func() {
			for j := range 20 {
				key := fmt.Sprintf("%d-%d", i, j)
				cacheWant(t, c, "["+key+"] <nil>", []string{"GET", key})
			}
		})
	}
	wg.Wait()
	if n := f.made.Load(); n > cacheConns {
		t.Errorf("%d connections", n)
	}
}
