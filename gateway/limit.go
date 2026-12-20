package main

import (
	"net/netip"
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
