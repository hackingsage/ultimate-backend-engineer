package main

import (
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// limitClock makes a limiter. Move its clock with the returned function.
func limitClock(perMinute float64, burst int) (*limiter, func(time.Duration)) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	l := newLimiter(perMinute, burst, func() time.Time { return now })
	return l, func(d time.Duration) { now = now.Add(d) }
}

func limitWant(t *testing.T, l *limiter, key string, want time.Duration) {
	t.Helper()
	ok, wait := l.allow(key)
	if ok != (want == 0) || wait != want {
		t.Fatalf("%s: allowed %v, wait %v; want a wait of %v", key, ok, wait, want)
	}
}

func TestLimitBucket(t *testing.T) {
	l, advance := limitClock(10, 3) // a token every 6 s
	for range 3 {
		limitWant(t, l, "a", 0)
	}
	for range 100 { // refused requests cost nothing
		limitWant(t, l, "a", 6*time.Second)
	}
	limitWant(t, l, "b", 0) // has a bucket of its own

	advance(4 * time.Second)
	limitWant(t, l, "a", 2*time.Second)
	advance(2*time.Second - 1)
	limitWant(t, l, "a", 1)
	advance(1)
	limitWant(t, l, "a", 0) // exactly when it was told to come back
	limitWant(t, l, "a", 6*time.Second)

	advance(9 * time.Second) // one token and a half
	limitWant(t, l, "a", 0)
	limitWant(t, l, "a", 3*time.Second)

	advance(time.Hour) // never more than the burst
	for range 3 {
		limitWant(t, l, "a", 0)
	}
	limitWant(t, l, "a", 6*time.Second)
}

// Whoever asks all the time gets the rate, however often the limiter cleans up.
func TestLimitLongRun(t *testing.T) {
	l, advance := limitClock(60, 5)
	allowed := 0
	for range 100_000 { // 1000 s
		if ok, _ := l.allow("a"); ok {
			allowed++
		}
		advance(10 * time.Millisecond)
	}
	if want := 5 + 999; allowed != want {
		t.Errorf("%d allowed, want %d", allowed, want)
	}
}

func TestLimitForgets(t *testing.T) {
	l, advance := limitClock(60, 10) // full again after 10 s
	for i := range 100_000 {         // 1000 s, a new address every time
		l.allow(strconv.Itoa(i))
		advance(10 * time.Millisecond)
		if n := len(l.recent) + len(l.older); n > 2000 { // two times 10 s
			t.Fatalf("%d buckets after %d addresses", n, i+1)
		}
	}
}

// A bucket may only be forgotten when it's full, whenever in the cleaning cycle it was emptied.
func TestLimitForgetsOnlyFullBuckets(t *testing.T) {
	for start := range 20 {
		l, advance := limitClock(60, 10) // full again after 10 s
		l.allow("other")
		advance(time.Duration(start) * 500 * time.Millisecond)
		for range 10 {
			limitWant(t, l, "a", 0)
		}
		for range 90 { // 9 s, while others keep the limiter cleaning up
			advance(100 * time.Millisecond)
			l.allow("other")
		}
		for range 9 {
			limitWant(t, l, "a", 0)
		}
		limitWant(t, l, "a", time.Second)
	}
}

func TestLimitConcurrent(t *testing.T) {
	l, _ := limitClock(60, 50)
	var allowed atomic.Int32
	var wg sync.WaitGroup
	for i := range 100 {
		wg.Go(func() {
			for range 20 {
				l.allow(strconv.Itoa(i))
				if ok, _ := l.allow("shared"); ok {
					allowed.Add(1)
				}
			}
		})
	}
	wg.Wait()
	if allowed.Load() != 50 {
		t.Errorf("%d allowed, want 50", allowed.Load())
	}
}

func TestLimitClientAddress(t *testing.T) {
	for in, want := range map[string]string{
		"192.0.2.7:51234":              "192.0.2.7",
		"[::ffff:192.0.2.7]:51234":     "192.0.2.7",
		"[2001:db8:1:2:3:4:5:6]:51234": "2001:db8:1:2::/64",
		"[2001:db8:1:2:ffff::1]:80":    "2001:db8:1:2::/64",
		"[2001:db8:1:3::1]:80":         "2001:db8:1:3::/64",
		"[fe80::1%eth0]:80":            "fe80::/64",
		"[::1]:80":                     "::/64",
		"@":                            "@", // a Unix socket
	} {
		if got := clientAddress(in); got != want {
			t.Errorf("%s: got %s, want %s", in, got, want)
		}
	}
}
