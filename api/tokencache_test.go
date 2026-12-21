package main

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const testCacheKey = "a key that only the ledgers have, and nobody else"

// remember gives a ledger a cache that is never too slow, and counts how often Postgres is asked about a token.
func (a *testApp) remember(addrs ...string) (asked *atomic.Int64) {
	a.rememberTokens(patient(testCache("", addrs...)), testCacheKey)
	asked = new(atomic.Int64)
	ask := a.tokens.ask
	a.tokens.ask = func(ctx context.Context, token string) (principal, time.Duration, error) {
		asked.Add(1)
		return ask(ctx, token)
	}
	return asked
}

// cacheForSuite switches the cache on for all tests if TEST_CACHE is set. "fake" is ours, anything else is the addresses
// of a real one. It returns the settings with which a separate program does the same.
func (a *testApp) cacheForSuite(t *testing.T) (env []string) {
	addrs := os.Getenv("TEST_CACHE")
	if addrs == "" {
		return nil
	}
	if addrs == "fake" {
		addrs = newFakeCache(t).addr
	}
	password := os.Getenv("CACHE_PASSWORD")
	a.rememberTokens(patient(testCache(password, strings.Split(addrs, ",")...)), testCacheKey)
	return []string{"CACHE_ADDRS=" + addrs, "CACHE_PASSWORD=" + password, "CACHE_KEY=" + testCacheKey}
}

// twoLedgers share a database and a cache.
func twoLedgers(t *testing.T) (one, two *testApp, f *fakeCache) {
	t.Helper()
	one, f = newTestApp(t), newFakeCache(t)
	b := newApp(one.pool, slog.New(slog.DiscardHandler))
	two = &testApp{b, b.routes()}
	one.remember(f.addr)
	two.remember(f.addr)
	return one, two, f
}

func (a *testApp) status(token string) int {
	status, _ := a.do("GET", "/v1/accounts", token, nil)
	return status
}

func TestTokensAreRemembered(t *testing.T) {
	t.Parallel()
	a, f := newTestApp(t), newFakeCache(t)
	asked := a.remember(f.addr)
	admin := a.admin(t)
	_, session := a.user(t)
	key := a.want(t, 201, "POST", "/v1/api-keys", session, obj{"name": "r", "scope": "read"})["key"].(string)
	asked.Store(0)
	before := a.tokens.hits.Load()
	for range 3 { // everything that a principal says must survive the trip
		a.want(t, 400, "POST", "/v1/deposits", admin, obj{}) // no Idempotency-Key, but an admin
		a.want(t, 403, "POST", "/v1/deposits", session, obj{})
		a.want(t, 200, "GET", "/v1/api-keys", session, nil)
		a.want(t, 200, "GET", "/v1/accounts", key, nil)
		a.want(t, 403, "GET", "/v1/api-keys", key, nil)
		a.want(t, 403, "POST", "/v1/accounts", key, obj{})
	}
	if n := asked.Load(); n != 2 { // the session was known already, from making the key
		t.Errorf("Postgres was asked %d times, want 2", n)
	}
	if n := a.tokens.hits.Load() - before; n != 16 {
		t.Errorf("%d hits, want 16", n)
	}
	for _, args := range f.commands("SET") {
		if ms, _ := strconv.Atoi(args[4]); ms > 5000 || args[len(args)-1] != "NX" {
			t.Errorf("%q", args)
		}
	}
	_, raw := a.do("GET", "/metrics", "", nil)
	if !strings.Contains(string(raw), "token_cache_lookups_total{result=\"hit\"} "+fmt.Sprint(a.tokens.hits.Load())+"\n") {
		t.Errorf("metrics: %s", raw)
	}
}

func TestUnknownTokensAreNotRemembered(t *testing.T) {
	t.Parallel()
	a, f := newTestApp(t), newFakeCache(t)
	asked := a.remember(f.addr)
	for range 2 {
		for _, token := range []string{"ses_unknown", "key_unknown"} {
			if got := a.status(token); got != 401 {
				t.Errorf("%s: %d", token, got)
			}
		}
	}
	if len(f.commands("SET")) != 0 || asked.Load() != 4 {
		t.Errorf("%q, and Postgres was asked %d times", f.commands("SET"), asked.Load())
	}
}

func TestNoSecretsInTheCache(t *testing.T) {
	t.Parallel()
	a, f := newTestApp(t), newFakeCache(t)
	a.remember(f.addr)
	_, token := a.user(t)
	a.status(token)
	a.want(t, 204, "DELETE", "/v1/sessions/current", token, nil)
	f.mu.Lock()
	seen := fmt.Sprint(f.log)
	f.mu.Unlock()
	hash := hashToken(token)
	for name, secret := range map[string]string{"token": token[4:], "hash": string(hash), "hash in hex": hex.EncodeToString(hash),
		"hash in base64": base64.RawStdEncoding.EncodeToString(hash), "hash in URL base64": base64.RawURLEncoding.EncodeToString(hash), "key": testCacheKey} {
		if strings.Contains(seen, secret) {
			t.Errorf("the cache has seen the %s: %s", name, seen)
		}
	}
}

// ANCHOR: logout_race

// A request reads the old state, then the user logs out, and then the request stores what it has read.
// TestDeletingIsNotEnough shows what happened if logging out only deleted the answer.
func TestMarkerStopsOldAnswers(t *testing.T) {
	t.Parallel()
	a, f := newTestApp(t), newFakeCache(t)
	a.remember(f.addr)
	_, token := a.user(t)
	hash := hashToken(token)

	at := a.tokens.now()
	old, left, err := a.lookUp(context.Background(), token) // the slow request reads: this token is fine
	if err != nil {
		t.Fatal(err)
	}
	a.want(t, 204, "DELETE", "/v1/sessions/current", token, nil) // the user logs out, and the marker is written
	a.tokens.store(hash, old, at, left)                          // NX: there's something already, so nothing happens

	if got := a.status(token); got != 401 {
		t.Errorf("after logging out, the token got %d", got)
	}
}

// ANCHOR_END: logout_race

// The same through the front door: one ledger is about to store its answer while the other one logs the user out.
func TestLogoutWhileAnotherLedgerStores(t *testing.T) {
	t.Parallel()
	one, two, f := twoLedgers(t)
	_, session := one.user(t)
	key := one.want(t, 201, "POST", "/v1/api-keys", session, obj{"name": "k", "scope": "read"})
	raceWithStore(t, one, two, f, key["key"].(string), session, "/v1/api-keys/"+key["id"].(string))
	f.mu.Lock()
	clear(f.data) // so that the session has to be stored again
	f.mu.Unlock()
	raceWithStore(t, one, two, f, session, session, "/v1/sessions/current")
}

func raceWithStore(t *testing.T, one, two *testApp, f *fakeCache, token, session, path string) {
	t.Helper()
	storing, goOn := make(chan bool), make(chan bool)
	var held atomic.Bool
	f.misbehave(func(args []string) string {
		if args[0] == "SET" && args[1] == cacheName(hashToken(token)) && held.CompareAndSwap(false, true) {
			storing <- true
			<-goOn
		}
		return ""
	}, nil)
	defer f.misbehave(nil, nil)
	status := make(chan int, 1)
	go func() { status <- one.status(token) }()
	<-storing
	two.want(t, 204, "DELETE", path, session, nil)
	close(goOn)
	if got := <-status; got != 200 { // it began before
		t.Errorf("%s: the request in progress got %d", path, got)
	}
	for _, a := range []*testApp{one, two} {
		if got := a.status(token); got != 401 {
			t.Errorf("%s: afterwards, the token got %d", path, got)
		}
	}
}

// ANCHOR: earlier_flight

// Somebody else's request with the same token has already been told "this one is fine", and is slow to say so. Then the
// user logs out, waits for the answer, and asks again. The new request must not share what the old one was told.
func TestNewRequestsDontGetOlderAnswers(t *testing.T) {
	t.Parallel()
	one, two, f := twoLedgers(t)
	_, token := one.user(t)
	one.status(token) // now it's remembered

	told, goOn := make(chan bool), make(chan bool)
	var held atomic.Bool
	f.misbehave(nil, func(args []string) {
		if args[0] == "GET" && held.CompareAndSwap(false, true) {
			told <- true
			<-goOn
		}
	})
	early, late := make(chan int, 1), make(chan int, 1)
	go func() { early <- one.status(token) }()
	<-told
	two.want(t, 204, "DELETE", "/v1/sessions/current", token, nil) // through another ledger
	go func() { late <- one.status(token) }()
	time.Sleep(100 * time.Millisecond) // it has arrived, and could share the early one's answer
	close(goOn)
	if a, b := <-early, <-late; a != 200 || b != 401 {
		t.Errorf("the early request got %d, want 200; the late one %d, want 401", a, b)
	}
}

// ANCHOR_END: earlier_flight

// The marker must come after the change. Before it, a request could still read the old state.
func TestMarkerComesAfterTheChange(t *testing.T) {
	t.Parallel()
	a, f := newTestApp(t), newFakeCache(t)
	a.remember(f.addr)
	_, token := a.user(t)
	left := int64(-1)
	f.misbehave(func(args []string) string {
		if args[0] == "SET" && args[2] == overMark {
			a.pool.QueryRow(context.Background(), "select count(*) from sessions").Scan(&left)
		}
		return ""
	}, nil)
	a.want(t, 204, "DELETE", "/v1/sessions/current", token, nil)
	if left != 0 {
		t.Errorf("%d sessions existed when the marker was written", left)
	}
}

// ANCHOR: late_marker

// Logging out can't wait for a cache that's away. But the old answer may still be in there, and come back with it.
func TestMarkerIsTriedAgain(t *testing.T) {
	t.Parallel()
	for name, sick := range map[string]func([]string) string{"no leader": answers("-NOLEADER wait\r\n"), "frozen": waitForever} {
		one, two, f := twoLedgers(t)
		_, token := one.user(t)
		one.status(token) // now it's remembered
		one.tokens.cache.timeout = 100 * time.Millisecond
		f.misbehave(sick, nil)
		one.want(t, 204, "DELETE", "/v1/sessions/current", token, nil)
		f.misbehave(nil, nil)
		waitFor(t, "the marker, "+name, func() bool {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.data[cacheName(hashToken(token))].text == overMark
		})
		if got := two.status(token); got != 401 {
			t.Errorf("%s: %d", name, got)
		}
	}
}

// ANCHOR_END: late_marker

// While we leave the cache alone, it may be back already, and others may be using it.
func TestMarkerDoesNotWaitForThePause(t *testing.T) {
	t.Parallel()
	one, two, f := twoLedgers(t)
	_, token := one.user(t)
	one.status(token)
	one.tokens.cache.pause = time.Hour
	one.tokens.cache.restUntil = time.Now().Add(time.Hour)
	one.want(t, 204, "DELETE", "/v1/sessions/current", token, nil)
	if got := two.status(token); got != 401 {
		t.Errorf("right after logging out, the other ledger said %d", got)
	}
	if n := len(f.commands("SET")); n != 2 {
		t.Errorf("%d SETs, want one answer and one marker", n)
	}
}

// ANCHOR: forged

// Whoever can write to the cache still can't become an admin.
func TestForgedAnswers(t *testing.T) {
	t.Parallel()
	a, f := newTestApp(t), newFakeCache(t)
	a.remember(f.addr)
	admin := a.admin(t)
	_, token := a.user(t)
	name := cacheName(hashToken(token))
	stored := func(token string) string {
		a.status(token)
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.data[cacheName(hashToken(token))].text
	}
	mine, admins := stored(token), stored(admin)
	for what, value := range map[string]string{
		"the admin's answer": admins,
		"mine, improved":     strings.Replace(mine, `"Admin":false`, `"Admin":true`, 1),
		"no seal":            strings.Replace(mine[32:], `"Admin":false`, `"Admin":true`, 1),
		"sealed with a guess": func() string {
			b := newTokenCache(nil, "another key, just as long as the right one", nil, nil)
			return b.seal(hashToken(token), answer{Who: principal{Admin: true, Scope: "write"}, At: time.Now().UnixMilli(), Life: 5000})
		}(),
		"nothing": "",
		"short":   "x",
	} {
		f.mu.Lock()
		f.data[name] = fakeValue{value, time.Now().Add(time.Hour)}
		f.mu.Unlock()
		before := a.tokens.badSeals.Load()
		if got := a.want(t, 403, "POST", "/v1/deposits", token, obj{}); got["code"] != "admin_required" {
			t.Errorf("%s: %v", what, got)
		}
		if n := a.tokens.badSeals.Load() - before; n != 1 || value == mine {
			t.Errorf("%s: %d bad seals counted", what, n)
		}
	}
}

// ANCHOR_END: forged

// Somebody kept a genuine answer, and puts it back after the user has logged out. Our own clock limits how long that works.
func TestOldAnswersAreRefused(t *testing.T) {
	t.Parallel()
	now := time.Now()
	c := newTokenCache(nil, testCacheKey, nil, nil)
	c.now = func() time.Time { return now }
	hash := hashToken("ses_x")
	for age, want := range map[time.Duration]bool{0: true, 4999 * time.Millisecond: true, 5 * time.Second: false, time.Hour: false,
		-time.Millisecond: false, -time.Hour: false} { // made in the future: another ledger's clock is ahead of ours
		sealed := c.seal(hash, answer{Who: principal{UserID: "u"}, At: now.Add(-age).UnixMilli(), Life: 5000})
		if p, fresh, genuine := c.open(hash, sealed); fresh != want || !genuine || want && p.UserID != "u" {
			t.Errorf("%v old: %v %v %v", age, p, fresh, genuine)
		}
	}
	sealed := c.seal(hash, answer{At: now.Add(-2 * time.Second).UnixMilli(), Life: 1500}) // the session had 1.5 s left
	if _, fresh, _ := c.open(hash, sealed); fresh {
		t.Error("an answer outlived its session")
	}
}

// A request stands still for longer than the marker lives, and only then stores what it has read.
func TestVeryLateStore(t *testing.T) {
	t.Parallel()
	a, f := newTestApp(t), newFakeCache(t)
	a.remember(f.addr)
	_, token := a.user(t)
	at := a.tokens.now()
	old, left, err := a.lookUp(context.Background(), token)
	if err != nil {
		t.Fatal(err)
	}
	a.want(t, 204, "DELETE", "/v1/sessions/current", token, nil)
	marker := f.commands("SET")[len(f.commands("SET"))-1]
	if life, _ := strconv.Atoi(marker[4]); marker[2] != overMark || len(marker) != 5 || life < 10_000 {
		t.Errorf("the marker: %q", marker)
	}
	f.mu.Lock()
	clear(f.data) // the marker's time is over
	f.mu.Unlock()
	a.tokens.now = func() time.Time { return at.Add(overLife) }
	a.tokens.store(hashToken(token), old, at, left)
	if got := a.status(token); got != 401 {
		t.Errorf("%d", got)
	}
}

func TestAnswerEndsWithTheSession(t *testing.T) {
	t.Parallel()
	a, f := newTestApp(t), newFakeCache(t)
	a.remember(f.addr)
	_, token := a.user(t)
	if _, err := a.pool.Exec(context.Background(), "update sessions set expires_at = now() + interval '1500 milliseconds'"); err != nil {
		t.Fatal(err)
	}
	if got := a.status(token); got != 200 {
		t.Fatalf("%d", got)
	}
	set := f.commands("SET")
	if ms, _ := strconv.Atoi(set[0][4]); ms > 1500 || ms < 1 {
		t.Errorf("remembered for %d ms", ms)
	}
	time.Sleep(1600 * time.Millisecond)
	if got := a.status(token); got != 401 {
		t.Errorf("after the end of the session: %d", got)
	}
}

// ANCHOR: rush

// 500 requests want the same answer in the same moment, and nobody has it yet.
func TestRushCausesOneQuery(t *testing.T) {
	t.Parallel()
	a, f := newTestApp(t), newFakeCache(t)
	asked := a.remember(f.addr)
	_, token := a.user(t)
	var wg sync.WaitGroup
	for range 500 {
		wg.Go(func() {
			if got := a.status(token); got != 200 {
				t.Errorf("%d", got)
			}
		})
	}
	wg.Wait()
	if n := asked.Load(); n != 1 {
		t.Errorf("Postgres was asked %d times, want 1", n)
	}
	t.Logf("500 requests asked the cache %d times", len(f.commands("GET")))
}

// ANCHOR_END: rush

func TestFlights(t *testing.T) {
	t.Parallel()
	started, finish := make(chan context.Context), make(chan principal)
	f := newFlights(func(ctx context.Context, token string) (principal, error) {
		started <- ctx
		select {
		case p := <-finish:
			return p, nil
		case <-ctx.Done():
			return principal{}, ctx.Err()
		}
	})
	type result struct {
		p   principal
		err error
	}
	ask := func(ctx context.Context) chan result {
		c := make(chan result, 1)
		go func() { p, err := f.who(ctx, "t"); c <- result{p, err} }()
		return c
	}
	waiting := func(n int) {
		t.Helper()
		waitFor(t, fmt.Sprintf("%d requests to wait for the next flight", n), func() bool {
			f.mu.Lock()
			defer f.mu.Unlock()
			next := f.next["t"]
			return n == 0 && next == nil || next != nil && next.waiting == n
		})
	}
	bg := context.Background()
	impatient, hangUp := context.WithCancel(bg)

	first := ask(bg)
	<-started
	starter := ask(impatient) // this one makes the next flight
	waiting(1)
	second, third := ask(bg), ask(bg)
	waiting(3)
	hangUp()
	if r := <-starter; r.err != context.Canceled {
		t.Errorf("whoever hangs up needn't wait: %v", r.err)
	}
	finish <- principal{UserID: "one"}
	<-started
	finish <- principal{UserID: "two"}
	if a, b, c := <-first, <-second, <-third; a.p.UserID != "one" || b.p.UserID != "two" || c.p.UserID != "two" || a.err != nil || b.err != nil || c.err != nil {
		t.Errorf("%v %v %v", a, b, c)
	}

	// The one who began the running flight hangs up. The others wait for the next one, and don't notice.
	impatient, hangUp = context.WithCancel(bg)
	fourth := ask(impatient)
	running := <-started
	fifth := ask(bg)
	waiting(1)
	hangUp()
	<-fourth
	select {
	case <-running.Done(): // nobody wants that answer any more, so Postgres needn't work for it
	case <-time.After(5 * time.Second):
		t.Error("the flight goes on for nobody")
	}
	<-started
	finish <- principal{UserID: "three"}
	if r := <-fifth; r.p.UserID != "three" || r.err != nil {
		t.Errorf("%v", r)
	}

	// Everybody hangs up before the next flight begins, and then somebody else comes.
	impatient, hangUp = context.WithCancel(bg)
	sixth := ask(bg)
	<-started
	seventh := ask(impatient)
	waiting(1)
	hangUp()
	<-seventh
	waiting(0)
	eighth := ask(bg)
	waiting(1)
	finish <- principal{UserID: "four"}
	<-started
	finish <- principal{UserID: "five"}
	if a, b := <-sixth, <-eighth; a.p.UserID != "four" || b.p.UserID != "five" || b.err != nil {
		t.Errorf("%v %v", a, b)
	}
	waitFor(t, "all of it to be forgotten", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return len(f.next) == 0
	})
}

// Whatever is wrong with the cache, the ledger answers from Postgres, and quickly.
func TestLedgerWithSickCache(t *testing.T) {
	t.Parallel()
	for name, addr := range sickCaches(t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newTestApp(t)
			a.remember(addr)
			a.tokens.cache.timeout = cacheTimeout
			_, token := a.user(t)
			start := time.Now()
			for range 100 {
				if got := a.status(token); got != 200 {
					t.Errorf("%d", got)
				}
			}
			if took := time.Since(start); took > 4*time.Second { // if each one waited: more than 5
				t.Errorf("100 requests took %v", took)
			}
			if n := a.tokens.failures.Load(); n != 100 {
				t.Errorf("%d failures counted", n)
			}
			a.want(t, 204, "DELETE", "/v1/sessions/current", token, nil)
			if got := a.status(token); got != 401 {
				t.Errorf("after logging out: %d", got)
			}
		})
	}
}

func TestCacheSettings(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://x")
	for _, c := range []struct {
		addrs, key, wrong string
	}{
		{"", "", ""},
		{"127.0.0.1:7001, 127.0.0.1:7002", strings.Repeat("k", 32), ""},
		{"127.0.0.1:7001", "", "CACHE_KEY"},
		{"127.0.0.1:7001", strings.Repeat("k", 31), "CACHE_KEY"},
		{"127.0.0.1", strings.Repeat("k", 32), "CACHE_ADDRS"},
		{"127.0.0.1:7001,", strings.Repeat("k", 32), "CACHE_ADDRS"},
	} {
		t.Setenv("CACHE_ADDRS", c.addrs)
		t.Setenv("CACHE_KEY", c.key)
		cfg, err := loadConfig()
		if c.wrong == "" && err != nil || c.wrong != "" && (err == nil || !strings.Contains(err.Error(), c.wrong)) {
			t.Errorf("%+v: %v", c, err)
		}
		if err == nil && c.addrs != "" && (len(cfg.cacheAddrs) != 2 || cfg.cacheAddrs[1] != "127.0.0.1:7002") {
			t.Errorf("%q", cfg.cacheAddrs)
		}
		if err != nil && c.key != "" && strings.Contains(err.Error(), c.key) {
			t.Error("the key is in the error message")
		}
	}
}
