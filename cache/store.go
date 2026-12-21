package main

import (
	"bytes"
	"container/heap"
	"math"
	"runtime"
	"strconv"
	"sync"
	"time"
)

// ANCHOR: overhead

// overhead is what a key costs besides its own bytes and those of its value: its entry, its places in the map
// and the heap, and what Go rounds up. With Go 1.27 on 64 bits, we measured 129 to 185 bytes for values of 10
// to 1000 bytes, depending on how full the map is. Large values are rounded up by more, at worst by a quarter.
// TestMemoryEstimate checks that Go uses between 0.8 and 1.3 times the whole estimate.
const overhead = 160

func (e *entry) size() int64 { return int64(overhead + len(e.key) + len(e.value)) }

// ANCHOR_END: overhead

// ANCHOR: store

// store is the data of one shard. One lock protects everything.
//
// shortcut: Go's maps never shrink. After a million small keys made way for a few large ones, the empty map
// still takes tens of megabytes that bytes doesn't include. Copy it into a new one if that ever matters.
type store struct {
	maxBytes int64
	now      func() time.Time

	mu       sync.Mutex
	entries  map[string]*entry
	bytes    int64
	byExpiry expiryHeap
	ring     entry // not a key, but where the list of all entries starts and ends
	changed  func(change)
}

// entry is one key. It's in the map to be found, in a list in the order of use, and in a heap if it expires.
type entry struct {
	key          string
	value        []byte    // replaced, but never modified, so it can be read without the lock
	expires      time.Time // zero: never
	slot         int       // in the heap, or -1
	newer, older *entry    // ring.older was used last, ring.newer has waited longest
}

func newStore(maxBytes int64, now func() time.Time) *store {
	s := &store{maxBytes: maxBytes, now: now, entries: map[string]*entry{}}
	s.ring.newer, s.ring.older = &s.ring, &s.ring
	return s
}

// ANCHOR_END: store

// ANCHOR: expiry_heap

// expiryHeap has the key that expires first at the front, and the others in only as much order as that needs.
// So finding out that nothing has expired is one comparison, and a changed expiry costs a few steps, even
// with a million keys. Redis tries keys at random instead: no extra memory, but some dead keys stay longer.
type expiryHeap []*entry

func (h expiryHeap) Len() int           { return len(h) }
func (h expiryHeap) Less(i, j int) bool { return h[i].expires.Before(h[j].expires) }
func (h expiryHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].slot, h[j].slot = i, j
}

func (h *expiryHeap) Push(x any) {
	e := x.(*entry)
	e.slot = len(*h)
	*h = append(*h, e)
}

func (h *expiryHeap) Pop() any {
	last := len(*h) - 1
	e := (*h)[last]
	(*h)[last] = nil // or the array would keep it alive
	*h = (*h)[:last]
	e.slot = -1
	return e
}

// ANCHOR_END: expiry_heap

func (s *store) setExpiry(e *entry, at time.Time) {
	e.expires = at
	switch {
	case at.IsZero() && e.slot >= 0:
		heap.Remove(&s.byExpiry, e.slot)
	case at.IsZero():
	case e.slot >= 0:
		heap.Fix(&s.byExpiry, e.slot)
	default:
		heap.Push(&s.byExpiry, e)
	}
}

// ANCHOR: list

// use makes e the entry that was used last. With a ring, no neighbour is ever missing.
func (s *store) use(e *entry) {
	if e.newer != nil { // nil only when it's new
		e.leaveList()
	}
	e.newer, e.older = &s.ring, s.ring.older
	e.older.newer, s.ring.older = e, e
}

func (e *entry) leaveList() {
	e.newer.older, e.older.newer = e.older, e.newer
}

// ANCHOR_END: list

// ANCHOR: find

// find returns the key's entry, or nil. An expired key doesn't exist any more, even if no sweep has come by.
func (s *store) find(key string, now time.Time) *entry {
	e := s.entries[key]
	if e != nil && e.expired(now) {
		s.remove(e)
		return nil
	}
	return e
}

func (e *entry) expired(now time.Time) bool { return !e.expires.IsZero() && !now.Before(e.expires) }

// remove is for deleted, expired and evicted keys alike.
func (s *store) remove(e *entry) {
	s.forget(e)
	if s.changed != nil {
		s.changed(change{Key: e.key, Deleted: true})
	}
}

func (s *store) forget(e *entry) {
	delete(s.entries, e.key)
	s.bytes -= e.size()
	e.leaveList()
	s.setExpiry(e, time.Time{})
}

// ANCHOR_END: find

// ANCHOR: put

// write stores a value, and nothing else: no eviction, and nobody is told.
func (s *store) write(key string, value []byte, expires time.Time) *entry {
	e := s.entries[key]
	if e == nil {
		e = &entry{key: key, slot: -1}
		s.entries[key] = e
		s.bytes += e.size()
	}
	s.bytes += int64(len(value) - len(e.value))
	e.value = value
	s.setExpiry(e, expires)
	s.use(e)
	return e
}

// put stores a value, and makes room for it. It refuses one that wouldn't fit even if it were alone.
func (s *store) put(key string, value []byte, expires, now time.Time) bool {
	if int64(overhead+len(key)+len(value)) > s.maxBytes {
		return false
	}
	s.tell(s.write(key, value, expires), now)
	for s.bytes > s.maxBytes {
		victim := s.ring.newer // never the new one: it was used last, and fits alone
		if len(s.byExpiry) > 0 && s.byExpiry[0].expired(now) {
			victim = s.byExpiry[0] // a dead key, before one that somebody may still want
		}
		s.remove(victim)
	}
	return true
}

// ANCHOR_END: put

// ANCHOR: tell

// onChange sets who is told about every change: sets, deletes, new expiry times, evictions, and expired keys
// when they're removed. f is called with the lock held, so it hears everything in the order in which it
// happened. For the same reason it must be quick, and must not call the store.
func (s *store) onChange(f func(change)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.changed = f
}

func (s *store) tell(e *entry, now time.Time) {
	if s.changed != nil {
		s.changed(e.asChange(now))
	}
}

func (e *entry) asChange(now time.Time) change {
	c := change{Key: e.key, Value: bytes.Clone(e.value)}
	if !e.expires.IsZero() {
		c.TTL = e.expires.Sub(now) // never 0, which would mean "for ever": expired keys don't get here
	}
	return c
}

// ANCHOR_END: tell

// ANCHOR: get_set

func (s *store) get(key string) ([]byte, bool) {
	s.mu.Lock()
	e := s.find(key, s.now())
	if e == nil {
		s.mu.Unlock()
		return nil, false
	}
	s.use(e)
	value := e.value
	s.mu.Unlock()
	return bytes.Clone(value), true // the slow part for a large value, and it doesn't need the lock
}

// set stores a value for ttl, or for ever if ttl is 0. With only "NX", it stores only a new key, and with
// "XX" only an existing one. It returns false if it stored nothing: because of only, or because the value
// is larger than all the memory we may use. Then the old value stays.
func (s *store) set(key string, value []byte, ttl time.Duration, only string) bool {
	value = bytes.Clone(value)
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	exists := s.find(key, now) != nil
	if only == "NX" && exists || only == "XX" && !exists {
		return false
	}
	return s.put(key, value, after(now, ttl), now)
}

// after is when something ends that lasts for ttl. 0 is for ever.
func after(now time.Time, ttl time.Duration) time.Time {
	if ttl == 0 {
		return time.Time{}
	}
	return now.Add(ttl)
}

// ANCHOR_END: get_set

func (s *store) del(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.find(key, s.now())
	if e != nil {
		s.remove(e)
	}
	return e != nil
}

// expire gives an existing key a new time to live. As in Redis, 0 or less deletes it.
func (s *store) expire(key string, ttl time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	e := s.find(key, now)
	switch {
	case e == nil:
		return false
	case ttl <= 0:
		s.remove(e)
	default:
		s.setExpiry(e, now.Add(ttl))
		s.use(e)
		s.tell(e, now)
	}
	return true
}

// ttl returns how long the key still has, or 0 for ever. Looking at a key this way doesn't count as using it.
func (s *store) ttl(key string) (left time.Duration, exists bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	e := s.find(key, now)
	if e == nil {
		return 0, false
	}
	if e.expires.IsZero() {
		return 0, true
	}
	return e.expires.Sub(now), true
}

// ANCHOR: incr

const (
	errNotInteger = respError("ERR value is not an integer or out of range")
	errOverflow   = respError("ERR increment or decrement would overflow")
	errNoRoom     = respError("ERR value is larger than the memory limit")
)

// incr adds to a number, and leaves its time to live alone. A missing key counts as 0.
func (s *store) incr(key string, by int64) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	var n int64
	var expires time.Time
	if e := s.find(key, now); e != nil {
		var err error
		n, err = strconv.ParseInt(string(e.value), 10, 64)
		if err != nil || strconv.FormatInt(n, 10) != string(e.value) { // Redis doesn't take "+1" or "007" either
			return 0, errNotInteger
		}
		expires = e.expires
	}
	if by > 0 && n > math.MaxInt64-by || by < 0 && n < math.MinInt64-by {
		return 0, errOverflow
	}
	n += by
	if !s.put(key, strconv.AppendInt(nil, n, 10), expires, now) {
		return 0, errNoRoom
	}
	return n, nil
}

// ANCHOR_END: incr

// ANCHOR: take

// bucketMark is the value of every bucket. It only says what the key is.
const bucketMark = "token bucket"

// take takes a token from the key's bucket. If there is none, it says how long until there is one. The bucket
// holds burst tokens, and perMinute of them grow back. Both must be more than 0.
//
// As in the gateway's limiter, a bucket is only the time at which it will be full again. That's also the
// moment from which it's as good as a new one, and can be forgotten. So we store it as the key's expiry, and
// nowhere else. The copy gets it as every other expiry, as time left, and so our clocks don't have to agree.
func (s *store) take(key string, perMinute float64, burst int) (ok bool, wait time.Duration) {
	perToken := max(time.Duration(float64(time.Minute)/perMinute), 1) // 0 would be a bucket that never expires
	fill := time.Duration(burst) * perToken
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	fullAt := now
	if e := s.find(key, now); e != nil && string(e.value) == bucketMark && !e.expires.IsZero() {
		fullAt = e.expires
		s.use(e) // even if we refuse: a bucket that is being hammered is the last one to throw away
	}
	fullAt = fullAt.Add(perToken)
	if wait := fullAt.Sub(now) - fill; wait > 0 {
		return false, wait // without saving, so that it cost nothing
	}
	s.put(key, []byte(bucketMark), fullAt, now) // if it can't fit, we forget it: better too generous than stuck
	return true, 0
}

// ANCHOR_END: take

// ANCHOR: apply

// apply does on the copy what happened at the leader. It never evicts, because the leader decides what goes,
// and tells us. And it tells nobody.
func (s *store) apply(c change) {
	value := bytes.Clone(c.Value)
	s.mu.Lock()
	defer s.mu.Unlock()
	if !c.Deleted {
		s.write(c.Key, value, after(s.now(), c.TTL))
	} else if e := s.entries[c.Key]; e != nil {
		s.forget(e)
	}
}

// ANCHOR_END: apply

// ANCHOR: snapshot

// snapshotBatch is how many bytes snapshot hands out before it lets others have the lock.
const snapshotBatch = 64 << 10

// snapshot calls f with every key, while the store goes on being used.
//
// What it guarantees: call onChange first, then snapshot, and let both put what they get into one queue.
// A store that is empty and applies that queue in order ends with the same keys, values and expiry times as
// this one. That holds because f is called with the lock held, as onChange is, so the queue has the order in
// which things happened: what f gets is the newest state of a key, and any later change comes after it. A key
// that is new, or removed, while we're on our way may be missing here, but then onChange has reported it.
// Nobody may call clear in between.
//
// What it doesn't give is a picture of one moment. Without onChange, it's of little use on a busy store.
// Like onChange, f must be quick and must not call the store.
func (s *store) snapshot(f func(change)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now, given := s.now(), int64(0)
	// Go allows a map to change during a loop over it: a removed key doesn't come up any more, a new one may or
	// may not, and all others come up exactly once. It only forbids doing both at the same time, and the lock
	// prevents that.
	for _, e := range s.entries {
		if given >= snapshotBatch {
			s.mu.Unlock()
			runtime.Gosched() // or we'd mostly have the lock again before anybody who waits for it wakes up
			s.mu.Lock()
			now, given = s.now(), 0
			if s.entries[e.key] != e {
				continue // it was removed while we didn't have the lock
			}
		}
		if !e.expired(now) {
			f(e.asChange(now))
		}
		given += e.size()
	}
}

// ANCHOR_END: snapshot

// clear removes everything, and tells nobody.
func (s *store) clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.entries) // the same map, so that a running snapshot finds nothing more in it
	s.byExpiry, s.bytes = nil, 0
	s.ring.newer, s.ring.older = &s.ring, &s.ring
}

// ANCHOR: sweep

// sweep removes up to max expired keys, and returns how many it removed. If that's max, there may be more.
func (s *store) sweep(max int) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	now, n := s.now(), 0
	for n < max && len(s.byExpiry) > 0 && s.byExpiry[0].expired(now) {
		s.remove(s.byExpiry[0])
		n++
	}
	return n
}

// stats returns the number of keys, and an estimate of the memory they use. It sweeps first, because expired
// keys don't count, and in small steps, because there may be many.
func (s *store) stats() (keys int, bytes int64) {
	for s.sweep(100) == 100 {
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.entries), s.bytes
}

// ANCHOR_END: sweep
