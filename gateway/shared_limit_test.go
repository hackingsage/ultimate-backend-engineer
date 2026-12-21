package main

import (
	"encoding/hex"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// The projects share no code, so each has a copy of the client. Correct both, or neither.
func TestCacheFilesAreCopies(t *testing.T) {
	for _, name := range []string{"cache.go", "cache_test.go"} {
		ours, err1 := os.ReadFile(name)
		theirs, err2 := os.ReadFile("../api/" + name)
		if err1 != nil || err2 != nil || string(ours) != string(theirs) {
			t.Errorf("%s differs from the one in api/ (%v, %v)", name, err1, err2)
		}
	}
}

// askFrom sends a request from an address, with a token if it isn't empty, and returns the status.
func askFrom(g *gateway, method, path, address, token string) int {
	r := httptest.NewRequest(method, path, nil)
	r.RemoteAddr = address + ":1234"
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	if w.Code == 429 && w.Header().Get("Retry-After") < "1" {
		return -1
	}
	return w.Code
}

// gatewayWithCache has small limits, and all the time in the world to ask the cache.
func gatewayWithCache(t *testing.T, change func(*config), addrs ...string) *gateway {
	t.Helper()
	g := newTestGateway(t, func(c *config) {
		c.Cache = &cacheConfig{Addresses: addrs}
		change(c)
	}, newFakeCopy(t, says(200)).URL)
	patient(g.cache)
	return g
}

// ANCHOR: two_gateways

// Two gateways together let through as much as one.
func TestTwoGatewaysShareLimits(t *testing.T) {
	t.Parallel()
	few := rate{PerMinute: 0.5, Burst: 5}
	for name, c := range map[string]struct {
		change       func(*config)
		method, path string
		token        string
	}{
		"address": {func(c *config) { c.Limits.Address = few }, "GET", "/v1/x", ""},
		"login":   {func(c *config) { c.Limits.Login = few }, "POST", "/v1/sessions", ""},
		"token":   {func(c *config) { c.Limits.Token = few }, "GET", "/v1/x", "t"},
	} {
		f := newFakeCache(t)
		one, two := gatewayWithCache(t, c.change, f.addr), gatewayWithCache(t, c.change, f.addr)
		allowed := 0
		for range 10 {
			for _, g := range []*gateway{one, two} {
				switch status := askFrom(g, c.method, c.path, "10.0.0.1", c.token); status {
				case 200:
					allowed++
				case 429:
				default:
					t.Errorf("%s: %d", name, status)
				}
			}
		}
		if allowed != 5 {
			t.Errorf("%s: together they allowed %d requests, want 5", name, allowed)
		}
		if n := one.metrics.get(`gateway_limit_checks_total{limit="` + name + `",counted="together"}`); n != 10 {
			t.Errorf("%s: the metrics say %d", name, n)
		}
	}
}

// ANCHOR_END: two_gateways

// ANCHOR: sick_cache

// Whatever is wrong with the cache, each gateway limits by itself, and nobody has to wait for long.
func TestSickCache(t *testing.T) {
	t.Parallel()
	for name, addr := range sickCaches(t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := gatewayWithCache(t, func(c *config) { c.Limits.Token = rate{PerMinute: 0.5, Burst: 5} }, addr)
			g.cache.timeout = cacheTimeout
			start, allowed := time.Now(), 0
			for range 300 {
				before := time.Now()
				if askFrom(g, "GET", "/v1/x", "10.0.0.1", "t") == 200 {
					allowed++
				}
				if took := time.Since(before); took > time.Second { // TestCacheTimeLimit is stricter; this has room for a busy machine
					t.Errorf("one request took %v", took)
				}
			}
			if allowed != 5 {
				t.Errorf("%d allowed, want 5", allowed)
			}
			// If each request waited, that would be 15 seconds.
			if took := time.Since(start); took > 5*time.Second {
				t.Errorf("all of them took %v", took)
			}
			if n := g.metrics.get(`gateway_limit_checks_total{limit="token",counted="alone"}`); n != 300 {
				t.Errorf("the metrics say %d", n)
			}
		})
	}
}

// ANCHOR_END: sick_cache

func TestCacheComesBack(t *testing.T) {
	t.Parallel()
	f := newFakeCache(t)
	g := gatewayWithCache(t, func(c *config) {}, f.addr)
	g.cache.pause = 50 * time.Millisecond
	f.setDown(true)
	askFrom(g, "GET", "/v1/x", "10.0.0.1", "")
	f.setDown(false)
	time.Sleep(g.cache.pause)
	askFrom(g, "GET", "/v1/x", "10.0.0.1", "")
	if together, alone := g.metrics.get(`gateway_limit_checks_total{limit="address",counted="together"}`), g.metrics.get(`gateway_limit_checks_total{limit="address",counted="alone"}`); together != 1 || alone != 1 {
		t.Errorf("%d checks together and %d alone, want 1 and 1", together, alone)
	}
}

// Requests that the address limit refuses must not use up the allowance of the token.
func TestRefusedRequestsCostNothingLater(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*gateway){"shared": func(*gateway) {}, "alone": func(g *gateway) { g.cache = nil }} {
		g := gatewayWithCache(t, func(c *config) {
			c.Limits.Address, c.Limits.Token = rate{PerMinute: 0.5, Burst: 3}, rate{PerMinute: 0.5, Burst: 5}
		}, newFakeCache(t).addr)
		change(g)
		for i := range 20 {
			if status := askFrom(g, "GET", "/v1/x", "10.0.0.1", "t"); (status == 200) != (i < 3) {
				t.Errorf("%s, request %d: %d", name, i+1, status)
			}
		}
		for i, want := range []int{200, 200, 429} { // the other two tokens are still there
			if status := askFrom(g, "GET", "/v1/x", "10.0.0.2", "t"); status != want {
				t.Errorf("%s, request %d from somewhere else: %d, want %d", name, i+1, status, want)
			}
		}
	}
}

// The time limit is for all checks of a request together, and not for each of them.
func TestSlowCache(t *testing.T) {
	t.Parallel()
	f := newFakeCache(t)
	f.misbehave(func([]string) string { time.Sleep(300 * time.Millisecond); return "" }, nil)
	g := gatewayWithCache(t, func(c *config) {}, f.addr)
	g.cache.timeout = 400 * time.Millisecond
	start := time.Now()
	if status := askFrom(g, "POST", "/v1/sessions", "10.0.0.1", "t"); status != 200 { // three checks
		t.Errorf("%d", status)
	}
	if took := time.Since(start); took < 300*time.Millisecond || took > 800*time.Millisecond {
		t.Errorf("it took %v", took)
	}
}

func TestNonsenseFromTheCache(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{"+OK\r\n", ":1\r\n", "$-1\r\n", "*0\r\n", "*1\r\n:0\r\n", "*2\r\n:2\r\n:0\r\n", "*2\r\n:0\r\n:-5\r\n", "*2\r\n+0\r\n+1\r\n",
		"*2\r\n:0\r\n:9223372036854775807\r\n", "*3\r\n:0\r\n:1\r\n:1\r\n"} {
		f := newFakeCache(t)
		f.misbehave(answers(raw), nil)
		g := gatewayWithCache(t, func(c *config) {}, f.addr)
		if status := askFrom(g, "GET", "/v1/x", "10.0.0.1", ""); status != 200 {
			t.Errorf("%q: %d", raw, status)
		}
		if n := g.metrics.get(`gateway_limit_checks_total{limit="address",counted="alone"}`); n != 1 {
			t.Errorf("%q was believed", raw)
		}
	}
}

func TestNoTokensInTheCache(t *testing.T) {
	t.Parallel()
	f := newFakeCache(t)
	g := gatewayWithCache(t, func(c *config) { c.Limits.Token = rate{PerMinute: 0.5, Burst: 5} }, f.addr)
	askFrom(g, "POST", "/v1/sessions", "10.0.0.1", "ses_secret")
	var keys []string
	for _, args := range f.commands("TAKE") {
		if all := strings.Join(args, " "); strings.Contains(all, "secret") || strings.Contains(all, hex.EncodeToString([]byte("secret"))) {
			t.Errorf("the token is readable in %q", all)
		}
		keys = append(keys, args[1])
		if strings.HasPrefix(args[1], "gateway:token:") && !slices.Equal(args[2:], []string{"0.5", "5"}) {
			t.Errorf("rate and burst: %q", args[2:])
		}
	}
	if len(keys) != 3 || keys[0] != "gateway:address:10.0.0.1" || keys[1] != "gateway:login:10.0.0.1" || !strings.HasPrefix(keys[2], "gateway:token:") || len(keys[2]) != len("gateway:token:")+64 {
		t.Errorf("%q", keys)
	}
}

func TestCacheConfig(t *testing.T) {
	const route = `"routes":[{"prefix":"/v1/","copies":["http://127.0.0.1:8081"]}]`
	c, err := tryConfig(t, `{"cache":{"addresses":["127.0.0.1:7001","127.0.0.1:7002"],"password":"file"},`+route+`}`)
	if err != nil || len(c.Cache.Addresses) != 2 || c.Cache.Password != "file" {
		t.Errorf("%+v %v", c.Cache, err)
	}
	for _, cache := range []string{`{}`, `{"addresses":[]}`, `{"addresses":["127.0.0.1"]}`, `{"addresses":["http://127.0.0.1:7001"]}`, `{"addresses":[""]}`, `{"addresses":[":7001"]}`} {
		if _, err := tryConfig(t, `{"cache":`+cache+`,`+route+`}`); err == nil || !strings.Contains(err.Error(), "cache") {
			t.Errorf("%s: %v", cache, err)
		}
	}
	t.Setenv("CACHE_PASSWORD", "environment")
	if c, err := tryConfig(t, `{"cache":{"addresses":["127.0.0.1:7001"],"password":"file"},`+route+`}`); err != nil || c.Cache.Password != "environment" {
		t.Errorf("%+v %v", c.Cache, err)
	}
	if c, err := tryConfig(t, `{`+route+`}`); err != nil || c.Cache != nil {
		t.Errorf("without a cache: %+v %v", c.Cache, err)
	}
}
