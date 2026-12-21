package main

import (
	"fmt"
	"math"
	"net/netip"
	"strconv"
	"sync"
	"time"
)

// ANCHOR: limiter

// limiter has a bucket of tokens for every key. A request takes one token, and they grow back at a steady rate.
//
// It remembers only *when each bucket will be full again*. The number of tokens follows from that, and a
// bucket whose time has passed is as good as a new one, so it can be forgotten.
type limiter struct {
	perToken time.Duration // until one token has grown back
	fill     time.Duration // until an empty bucket is full
	now      func() time.Time

	mu     sync.Mutex
	recent map[string]time.Time // buckets used since turned
	older  map[string]time.Time // the ones from before
	turned time.Time
}

func newLimiter(perMinute float64, burst int, now func() time.Time) *limiter {
	perToken := time.Duration(float64(time.Minute) / perMinute)
	return &limiter{perToken: perToken, fill: time.Duration(burst) * perToken, now: now}
}

// ANCHOR_END: limiter

// ANCHOR: allow

// allow takes a token from the key's bucket. If there is none, it says how long until there is one.
func (l *limiter) allow(key string) (ok bool, wait time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if now.Sub(l.turned) >= l.fill {
		// Nobody has touched the older buckets for at least the time it takes to fill one, so all of them
		// are full. Dropping the whole map means that no request ever has to search it for old ones.
		l.older, l.recent, l.turned = l.recent, map[string]time.Time{}, now
	}
	fullAt, found := l.recent[key]
	if !found {
		fullAt = l.older[key]
	}
	if fullAt.Before(now) {
		fullAt = now // tokens that don't fit are lost
	}
	fullAt = fullAt.Add(l.perToken)
	if wait := fullAt.Sub(now) - l.fill; wait > 0 {
		return false, wait // without saving, so that it cost nothing
	}
	l.recent[key] = fullAt
	return true, 0
}

// ANCHOR_END: allow

// ANCHOR: shared_limit

// limit is one line of the configuration. With a cache, all gateways count together, and alone is for the times when
// the cache doesn't answer. Better a limit that's too generous for a moment than a gateway that stands still.
type limit struct {
	name  string
	rate  rate
	alone *limiter
}

func newLimit(name string, r rate) *limit {
	return &limit{name, r, newLimiter(r.PerMinute, r.Burst, time.Now)}
}

func (g *gateway) allow(l *limit, key string, deadline time.Time) (ok bool, wait time.Duration) {
	if g.cache == nil {
		return l.alone.allow(key)
	}
	ok, wait, err := g.cache.take(deadline, "gateway:"+l.name+":"+key, l.rate)
	counted := "together"
	if err != nil {
		counted = "alone"
		ok, wait = l.alone.allow(key)
	}
	g.metrics.count(fmt.Sprintf("gateway_limit_checks_total{limit=%q,counted=%q}", l.name, counted))
	return ok, wait
}

// take takes a token from a bucket in the cache. It's one command there. If we read the bucket, decided, and wrote it
// back, then two gateways could both take the last token.
func (c *cache) take(deadline time.Time, key string, r rate) (ok bool, wait time.Duration, err error) {
	replies, err := c.do(deadline, []string{"TAKE", key, strconv.FormatFloat(r.PerMinute, 'f', -1, 64), strconv.Itoa(r.Burst)})
	if err != nil {
		return false, 0, err
	}
	if list, _ := replies[0].([]any); len(list) == 2 {
		taken, ok1 := list[0].(int64)
		ms, ok2 := list[1].(int64)
		if ok1 && ok2 && (taken == 0 || taken == 1) && ms >= 0 && ms <= math.MaxInt64/int64(time.Millisecond) {
			return taken == 1, max(time.Duration(ms), 1) * time.Millisecond, nil // "come back in 0 seconds" helps nobody
		}
	}
	return false, 0, fmt.Errorf("the cache answered %v", replies[0])
}

// ANCHOR_END: shared_limit

// ANCHOR: client_address

// clientAddress turns http.Request.RemoteAddr into a key for a limiter. An IPv6 address counts as its /64,
// because one customer usually gets that many, and could use a new address for every request.
func clientAddress(remoteAddr string) string {
	ap, err := netip.ParseAddrPort(remoteAddr)
	if err != nil {
		return remoteAddr // not from the network, such as a Unix socket
	}
	addr := ap.Addr().Unmap() // IPv4 may come written as IPv6
	if addr.Is4() {
		return addr.String()
	}
	network, _ := addr.Prefix(64) // fails only for more bits than an address has
	return network.String()
}

// ANCHOR_END: client_address
