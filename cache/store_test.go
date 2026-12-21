package main

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// storeClock is a clock that only moves when it's told to. Several goroutines may use it.
type storeClock struct{ passed atomic.Int64 }

func (c *storeClock) now() time.Time          { return time.Unix(1_800_000_000, c.passed.Load()) }
func (c *storeClock) advance(d time.Duration) { c.passed.Add(int64(d)) }

func storeNew(maxBytes int64) (*store, *storeClock) {
	c := &storeClock{}
	return newStore(maxBytes, c.now), c
}

// storeHas looks without using the key.
func storeHas(s *store, keys ...string) string {
	var found []string
	for _, k := range keys {
		if _, ok := s.ttl(k); ok {
			found = append(found, k)
		}
	}
	return strings.Join(found, " ")
}

func storeDump(s *store) map[string]change {
	all := map[string]change{}
	s.snapshot(func(c change) { all[c.Key] = c })
	return all
}

func storeRecord(s *store) *[]string {
	var log []string
	s.onChange(func(c change) {
		if c.Deleted {
			log = append(log, "-"+c.Key)
		} else {
			log = append(log, fmt.Sprintf("%s=%s %v", c.Key, c.Value, c.TTL))
		}
	})
	return &log
}

func TestSet(t *testing.T) {
	s, _ := storeNew(1 << 20)
	if _, ok := s.get("k"); ok || s.del("k") || s.expire("k", time.Second) || s.set("k", nil, 0, "XX") {
		t.Error("a missing key exists")
	}
	if !s.set("k", []byte("1"), 0, "NX") || s.set("k", []byte("2"), 0, "NX") {
		t.Error("NX must store exactly once")
	}
	if v, ok := s.get("k"); !ok || string(v) != "1" {
		t.Errorf("got %q, %v", v, ok)
	}
	if !s.set("k", []byte("3"), 0, "XX") || !s.set("k", []byte{}, 0, "") {
		t.Error("an existing key wasn't replaced")
	}
	if v, ok := s.get("k"); !ok || v == nil || len(v) != 0 {
		t.Errorf("got %#v, %v, want an empty value", v, ok)
	}
	if !s.del("k") || s.del("k") {
		t.Error("del must find it exactly once")
	}
	if keys, size := s.stats(); keys != 0 || size != 0 {
		t.Errorf("%d keys, %d bytes left", keys, size)
	}
}

func TestExpiry(t *testing.T) {
	s, clock := storeNew(1 << 20)
	s.set("k", []byte("5"), time.Second, "")
	clock.advance(400 * time.Millisecond)
	if left, ok := s.ttl("k"); left != 600*time.Millisecond || !ok {
		t.Errorf("%v left, %v", left, ok)
	}
	s.incr("k", 1)
	if left, _ := s.ttl("k"); left != 600*time.Millisecond {
		t.Errorf("incr changed the time to live to %v", left)
	}
	s.set("k", []byte("5"), 0, "")
	if left, ok := s.ttl("k"); left != 0 || !ok {
		t.Errorf("set kept the time to live: %v", left)
	}
	clock.advance(time.Hour)
	if storeHas(s, "k") != "k" {
		t.Error("a key without expiry is gone")
	}
	if !s.expire("k", 0) || storeHas(s, "k") != "" {
		t.Error("expire with 0 must delete")
	}
}

// Nothing may see a key at or after its last moment, even though no sweep has run.
func TestExpiredIsInvisible(t *testing.T) {
	for name, gone := range map[string]func(s *store) bool{
		"get":      func(s *store) bool { _, ok := s.get("k"); return !ok },
		"set NX":   func(s *store) bool { return s.set("k", nil, 0, "NX") },
		"set XX":   func(s *store) bool { return !s.set("k", nil, 0, "XX") },
		"del":      func(s *store) bool { return !s.del("k") },
		"expire":   func(s *store) bool { return !s.expire("k", time.Hour) },
		"ttl":      func(s *store) bool { return storeHas(s, "k") == "" },
		"incr":     func(s *store) bool { n, err := s.incr("k", 1); return n == 1 && err == nil },
		"take":     func(s *store) bool { ok, _ := s.take("k", 60, 1); return ok },
		"snapshot": func(s *store) bool { return len(storeDump(s)) == 0 },
		"stats":    func(s *store) bool { keys, size := s.stats(); return keys == 0 && size == 0 },
	} {
		s, clock := storeNew(1 << 20)
		s.set("k", []byte("7"), time.Second, "")
		clock.advance(time.Second - 1)
		if storeHas(s, "k") != "k" {
			t.Errorf("%s: gone too early", name)
		}
		clock.advance(1)
		if !gone(s) {
			t.Errorf("%s sees an expired key", name)
		}
	}
}

func TestSweep(t *testing.T) {
	s, clock := storeNew(1 << 20)
	for i := range 10 {
		s.set(fmt.Sprint(i), nil, time.Duration(10-i)*time.Second, "")
	}
	s.set("stays", nil, 0, "")
	clock.advance(7 * time.Second)
	log := storeRecord(s)
	for _, want := range []int{3, 3, 1, 0} {
		if n := s.sweep(3); n != want {
			t.Errorf("swept %d, want %d", n, want)
		}
	}
	if want := []string{"-9", "-8", "-7", "-6", "-5", "-4", "-3"}; !slices.Equal(*log, want) {
		t.Errorf("told %v, want %v", *log, want)
	}
	if keys, _ := s.stats(); keys != 4 {
		t.Errorf("%d keys left, want 4", keys)
	}
}

func TestIncr(t *testing.T) {
	s, _ := storeNew(1 << 20)
	for _, by := range []int64{5, -7, 0} {
		s.incr("n", by)
	}
	if v, _ := s.get("n"); string(v) != "-2" {
		t.Errorf("got %q", v)
	}
	for _, bad := range []string{"", "x", "1.5", " 1", "+1", "007", "-0", "9223372036854775808"} {
		s.set("bad", []byte(bad), 0, "")
		if _, err := s.incr("bad", 1); !errors.Is(err, errNotInteger) {
			t.Errorf("%q: %v", bad, err)
		}
	}
	for _, c := range []struct{ start, by int64 }{{math.MaxInt64, 1}, {1, math.MaxInt64}, {math.MinInt64, -1}, {-1, math.MinInt64}} {
		start := strconv.FormatInt(c.start, 10)
		s.set("edge", []byte(start), 0, "")
		if _, err := s.incr("edge", c.by); !errors.Is(err, errOverflow) {
			t.Errorf("%d + %d: %v", c.start, c.by, err)
		}
		if v, _ := s.get("edge"); string(v) != start {
			t.Errorf("after an overflow it's %q", v)
		}
		if n, err := s.incr("edge", -c.by/2); err != nil {
			t.Errorf("%d - %d/2: %d, %v", c.start, c.by, n, err)
		}
	}
}

func TestEviction(t *testing.T) {
	const each = overhead + 1 + 10
	s, clock := storeNew(3 * each)
	value := bytes.Repeat([]byte("v"), 10)
	fill := func() {
		s.clear()
		for _, k := range []string{"a", "b", "c"} {
			s.set(k, value, 0, "")
		}
	}
	for _, c := range []struct {
		name string
		do   func()
		want string
	}{
		{"nothing", func() {}, "b c d"},
		{"get", func() { s.get("a") }, "a c d"},
		{"ttl", func() { s.ttl("a") }, "b c d"},
		{"set", func() { s.set("a", value, 0, "") }, "a c d"},
		{"refused set", func() { s.set("a", value, 0, "NX") }, "b c d"},
		{"expire", func() { s.expire("a", time.Hour) }, "a c d"},
		{"a dead key goes before a live one", func() { s.expire("c", time.Second); clock.advance(time.Second) }, "a b d"},
	} {
		fill()
		c.do()
		s.set("d", value, 0, "")
		if got := storeHas(s, "a", "b", "c", "d"); got != c.want {
			t.Errorf("%s: %q left, want %q", c.name, got, c.want)
		}
	}
	fill()
	log := storeRecord(s)
	s.set("d", bytes.Repeat([]byte("v"), 2*each), 0, "")
	if got := storeHas(s, "a", "b", "c", "d"); got != "d" || !slices.Equal((*log)[1:], []string{"-a", "-b", "-c"}) {
		t.Errorf("%q left, told %.200q", got, *log)
	}
}

// A bucket that somebody keeps hammering must not be the one that's thrown away, or they get new tokens.
func TestRefusedBucketStays(t *testing.T) {
	s, _ := storeNew(3 * (overhead + 20))
	s.take("bucket", 1, 1)
	for i := range 10 {
		if ok, _ := s.take("bucket", 1, 1); ok {
			t.Fatalf("after %d other keys, the bucket was forgotten", i)
		}
		s.set(fmt.Sprint(i), nil, 0, "")
	}
}

func TestTooLarge(t *testing.T) {
	s, _ := storeNew(overhead + 1 + 10)
	s.set("k", []byte("old"), 0, "")
	log := storeRecord(s)
	if s.set("k", make([]byte, 11), 0, "") || s.set("new", make([]byte, 11), 0, "") {
		t.Error("a value that can't fit was accepted")
	}
	if v, _ := s.get("k"); string(v) != "old" || len(*log) != 0 {
		t.Errorf("the old value is %q now, told %v", v, *log)
	}
	if !s.set("k", make([]byte, 10), 0, "") {
		t.Error("a value that just fits was refused")
	}
	if _, err := s.incr("a long name for a key", 1); !errors.Is(err, errNoRoom) {
		t.Errorf("incr: %v", err)
	}
	if ok, _ := s.take("a long name for a key", 1, 1); !ok {
		t.Error("take must be generous when it can't remember")
	}
}

func TestNobodyCanChangeOurBytes(t *testing.T) {
	s, _ := storeNew(1 << 20)
	spoil := func(b []byte) {
		for i := range b {
			b[i] = 'X'
		}
	}
	s.onChange(func(c change) { spoil(c.Value) })
	mine := []byte("good")
	s.set("k", mine, 0, "")
	spoil(mine)
	got, _ := s.get("k")
	spoil(got)
	s.snapshot(func(c change) { spoil(c.Value) })
	s.expire("k", time.Hour)
	mine = []byte("good")
	s.apply(change{Key: "applied", Value: mine})
	spoil(mine)
	for _, k := range []string{"k", "applied"} {
		if v, _ := s.get(k); string(v) != "good" {
			t.Errorf("%s is %q", k, v)
		}
	}
}

func TestOnChangeOrder(t *testing.T) {
	s, clock := storeNew(3 * (overhead + 13))
	log := storeRecord(s)
	s.set("a", []byte("1"), 0, "")
	s.incr("a", 1)
	s.expire("a", 3*time.Second)
	s.incr("a", 1)
	s.get("a")
	s.ttl("a")
	s.incr("a", math.MaxInt64) // fails
	s.take("b", 60, 1)
	s.take("b", 60, 1) // refused
	s.set("c", nil, time.Minute, "")
	s.set("d", nil, 0, "") // evicts a
	clock.advance(time.Second)
	s.get("b") // expired
	s.del("c")
	s.del("c")
	s.expire("d", -1)
	s.apply(change{Key: "e"})
	s.clear()
	want := []string{"a=1 0s", "a=2 0s", "a=2 3s", "a=3 3s", "b=token bucket 1s", "c= 1m0s", "d= 0s", "-a", "-b", "-c", "-d"}
	if !slices.Equal(*log, want) {
		t.Errorf("got  %q\nwant %q", *log, want)
	}
}

func TestTake(t *testing.T) {
	s, clock := storeNew(1 << 20)
	take := func(want bool, wantWait time.Duration) {
		t.Helper()
		if ok, wait := s.take("b", 60, 3); ok != want || wait != wantWait {
			t.Errorf("got %v, %v, want %v, %v", ok, wait, want, wantWait)
		}
	}
	for range 3 {
		take(true, 0)
	}
	take(false, time.Second)
	clock.advance(300 * time.Millisecond)
	log := storeRecord(s)
	take(false, 700*time.Millisecond)
	if left, _ := s.ttl("b"); left != 2700*time.Millisecond || len(*log) != 0 {
		t.Errorf("a refusal changed something: %v left, told %v", left, *log)
	}
	clock.advance(700 * time.Millisecond)
	take(true, 0)
	take(false, time.Second)
	clock.advance(3*time.Second - 1)
	if keys, _ := s.stats(); keys != 1 {
		t.Error("forgotten before it was full")
	}
	clock.advance(1)
	if keys, _ := s.stats(); keys != 0 {
		t.Error("a full bucket is still there")
	}
	clock.advance(time.Hour)
	for range 3 { // and not more than 3, after all that time
		take(true, 0)
	}
	take(false, time.Second)

	for _, ttl := range []time.Duration{0, time.Hour} {
		s.set("b", []byte("something else"), ttl, "")
		take(true, 0)
		if left, _ := s.ttl("b"); left != time.Second {
			t.Errorf("over another value: %v left", left)
		}
	}
	s.set("b", []byte(bucketMark), 0, "") // anybody may write this
	take(true, 0)
	if left, _ := s.ttl("b"); left != time.Second {
		t.Errorf("over a mark without expiry: %v left", left)
	}
	// So fast that a token takes less than a nanosecond. The copy must not get a TTL of 0, which is "for ever".
	*log = nil
	if s.take("fast", 1e12, 1); len(*log) != 1 || !strings.HasSuffix((*log)[0], " 1ns") {
		t.Errorf("told %v", *log)
	}
}

// The copy takes over in the middle, on a machine whose clock is years off.
func TestTakeGoesOnAtTheCopy(t *testing.T) {
	leader, _ := storeNew(1 << 20)
	other := &storeClock{}
	other.advance(-10 * 365 * 24 * time.Hour)
	follower := newStore(1<<20, other.now)
	leader.onChange(follower.apply)
	leader.take("b", 60, 3)
	leader.take("b", 60, 3)
	for i, want := range []bool{true, false} {
		if ok, _ := follower.take("b", 60, 3); ok != want {
			t.Errorf("take %d at the copy: %v", i, ok)
		}
	}
	other.advance(time.Second)
	if ok, _ := follower.take("b", 60, 3); !ok {
		t.Error("no token grew back at the copy")
	}
}

func TestApply(t *testing.T) {
	s, clock := storeNew(1) // so small that anything would be evicted
	log := storeRecord(s)
	s.apply(change{Key: "a", Value: []byte("1")})
	s.apply(change{Key: "b", Value: []byte("2"), TTL: time.Second})
	s.apply(change{Key: "gone", Deleted: true})
	if got := storeDump(s); len(got) != 2 || got["b"].TTL != time.Second || string(got["a"].Value) != "1" {
		t.Errorf("got %v", got)
	}
	s.apply(change{Key: "a", Deleted: true})
	if storeHas(s, "a", "b") != "b" || len(*log) != 0 {
		t.Errorf("%q left, told %v", storeHas(s, "a", "b"), *log)
	}
	clock.advance(time.Second)
	if storeHas(s, "b") != "" {
		t.Error("didn't expire at the copy")
	}
}

func TestClear(t *testing.T) {
	s, clock := storeNew(1 << 20)
	log := storeRecord(s)
	s.set("a", nil, time.Second, "")
	s.set("b", nil, 0, "")
	*log = nil
	s.clear()
	if keys, size := s.stats(); keys != 0 || size != 0 || len(*log) != 0 {
		t.Errorf("%d keys, %d bytes, told %v", keys, size, *log)
	}
	s.set("a", nil, 0, "")
	clock.advance(time.Hour)
	if keys, size := s.stats(); keys != 1 || size != overhead+1 {
		t.Errorf("used again: %d keys, %d bytes", keys, size)
	}
}

// ANCHOR: model

// storeModel does the same as store, and is so slow and simple that it's easy to believe: a map, and a slice
// with the keys in the order of use.
type storeModel struct {
	maxBytes int64
	now      time.Time
	data     map[string]storeModelEntry
	order    []string // the one that waited longest is first
}

type storeModelEntry struct {
	value   string
	expires time.Time
}

func (m *storeModel) expire() {
	for k, e := range m.data {
		if !e.expires.IsZero() && !e.expires.After(m.now) {
			m.del(k)
		}
	}
}

func (m *storeModel) size() (n int64) {
	for k, e := range m.data {
		n += int64(overhead + len(k) + len(e.value))
	}
	return n
}

func (m *storeModel) del(k string) bool {
	_, ok := m.data[k]
	delete(m.data, k)
	m.order = slices.DeleteFunc(m.order, func(o string) bool { return o == k })
	return ok
}

func (m *storeModel) use(k string) {
	m.order = append(slices.DeleteFunc(m.order, func(o string) bool { return o == k }), k)
}

func (m *storeModel) put(k, v string, expires time.Time) bool {
	if int64(overhead+len(k)+len(v)) > m.maxBytes {
		return false
	}
	m.data[k] = storeModelEntry{v, expires}
	m.use(k)
	for m.size() > m.maxBytes {
		m.del(m.order[0])
	}
	return true
}

// ANCHOR_END: model

func TestAgainstModel(t *testing.T) {
	for seed := range uint64(10) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) { storeCompare(t, rand.New(rand.NewPCG(seed, 0))) })
	}
}

func storeCompare(t *testing.T, r *rand.Rand) {
	const maxBytes = 12 * (overhead + 20)
	s, clock := storeNew(maxBytes)
	m := &storeModel{maxBytes: maxBytes, now: clock.now(), data: map[string]storeModelEntry{}}
	far := &storeClock{} // the copy's clock runs as fast, but shows another time
	far.advance(12345 * time.Hour)
	follower := newStore(maxBytes, far.now)
	s.onChange(follower.apply)
	evictions, refused := 0, 0

	for step := range 2000 {
		k := fmt.Sprint("key", r.IntN(25))
		ttl := time.Duration(r.IntN(4)) * 500 * time.Millisecond
		var did string
		var got, want any
		m.expire()
		e, exists := m.data[k]
		before := len(m.data)
		switch op := r.IntN(12); op {
		case 0, 1:
			v, ok := s.get(k)
			if exists {
				m.use(k)
			}
			did, got, want = "get", fmt.Sprint(string(v), ok), fmt.Sprint(e.value, exists)
		case 2, 3, 4, 5:
			only := []string{"", "", "NX", "XX"}[r.IntN(4)]
			v := strconv.Itoa(r.IntN(100))
			switch r.IntN(20) {
			case 0:
				v = strings.Repeat("v", r.IntN(maxBytes+100))
			case 1, 2, 3, 4, 5:
				v = strings.Repeat("v", r.IntN(200))
			}
			did, got = "set "+only, s.set(k, []byte(v), ttl, only)
			ok := (only != "NX" || !exists) && (only != "XX" || exists)
			if ok {
				expires := time.Time{}
				if ttl > 0 {
					expires = m.now.Add(ttl)
				}
				ok = m.put(k, v, expires)
			}
			want = ok
		case 6:
			did, got, want = "del", s.del(k), m.del(k)
		case 7:
			did, got, want = "expire", s.expire(k, ttl), exists
			if exists && ttl == 0 {
				m.del(k)
			} else if exists {
				m.put(k, e.value, m.now.Add(ttl))
			}
		case 8:
			by := int64(r.IntN(10) - 5)
			n, err := s.incr(k, by)
			old, bad := strconv.ParseInt(cmp.Or(e.value, "0"), 10, 64)
			if exists && e.value == "" {
				bad = strconv.ErrSyntax
			}
			did, got, want = "incr", fmt.Sprint(n, err != nil), fmt.Sprint(old+by, false)
			if bad != nil {
				want = fmt.Sprint(0, true)
			} else {
				m.put(k, fmt.Sprint(old+by), e.expires)
			}
		case 9, 10:
			perToken, burst := time.Second/time.Duration(1+r.IntN(4)), 1+r.IntN(3)
			ok, wait := s.take(k, float64(time.Minute/perToken), burst)
			var missing time.Duration // until it's full
			if exists && e.value == bucketMark && !e.expires.IsZero() {
				missing = e.expires.Sub(m.now)
				m.use(k)
			}
			full := time.Duration(burst) * perToken
			did, got = "take", fmt.Sprint(ok, wait)
			if missing+perToken <= full {
				want = fmt.Sprint(true, time.Duration(0))
				m.put(k, bucketMark, m.now.Add(missing+perToken))
			} else {
				refused++
				want = fmt.Sprint(false, missing+perToken-full)
			}
		case 11:
			d := time.Duration(r.IntN(5)) * 100 * time.Millisecond
			clock.advance(d)
			far.advance(d)
			m.now = clock.now()
			m.expire()
			before = len(m.data)
			if s.sweep(r.IntN(3)); r.IntN(2) == 0 {
				follower.sweep(r.IntN(3)) // the copy may be ahead or behind with this. It mustn't matter.
			}
		}
		if len(m.data) < before && strings.HasPrefix(did, "set") {
			evictions++
		}
		if got != want {
			t.Fatalf("step %d: %s %s: got %.80v, want %.80v", step, did, k, got, want)
		}
		// Every tenth step, so that expired keys also stay around for a while: stats sweeps.
		if step%10 == 0 {
			keys, size := s.stats()
			if keys != len(m.data) || size != m.size() || size > maxBytes {
				t.Fatalf("step %d: %s: %d keys, %d bytes, want %d, %d", step, did, keys, size, len(m.data), m.size())
			}
			if keys, copied := follower.stats(); keys != len(m.data) || copied != size {
				t.Fatalf("step %d: %s: the copy has %d keys, %d bytes, want %d, %d", step, did, keys, copied, len(m.data), size)
			}
		}
		all := map[string]change{}
		for k, e := range m.data {
			c := change{Key: k, Value: []byte(e.value)}
			if !e.expires.IsZero() {
				c.TTL = e.expires.Sub(m.now)
			}
			all[k] = c
		}
		if got := storeDump(s); !reflect.DeepEqual(got, all) {
			t.Fatalf("step %d: %s %s:\n got %v\nwant %v", step, did, k, got, all)
		}
		if got := storeDump(follower); !reflect.DeepEqual(got, all) {
			t.Fatalf("step %d: %s %s: the copy has\n     %v\nwant %v", step, did, k, got, all)
		}
	}
	if evictions < 10 || refused < 5 {
		t.Errorf("only %d evictions and %d refusals: this proves little", evictions, refused)
	}
}

// ANCHOR: snapshot_test

// The promise in snapshot's comment, while several goroutines change everything, and time passes.
func TestSnapshotOfBusyStore(t *testing.T) {
	for round := range 5 {
		// The store reads the clock with its lock held. The queue needs that same reading, because the time may
		// have moved on by the time that a callback looks.
		var clock storeClock
		var read time.Time
		s := newStore(7<<20, func() time.Time { read = clock.now(); return read })
		for i := range 30_000 {
			s.set(fmt.Sprint(i), []byte("before"), time.Duration(i%3)*20*time.Millisecond, "")
		}
		// Both callbacks run with the store's lock held, so they need no lock of their own for the queue.
		type queued struct {
			change
			at       time.Time
			snapshot bool
		}
		var queue []queued
		s.onChange(func(c change) { queue = append(queue, queued{c, read, false}) })

		var stop atomic.Bool
		var workers sync.WaitGroup
		for w := range 4 {
			workers.Go(func() {
				r := rand.New(rand.NewPCG(uint64(round), uint64(w)))
				for !stop.Load() {
					k := fmt.Sprint(r.IntN(35_000)) // some of them are new
					switch r.IntN(8) {
					case 0:
						s.del(k)
					case 1:
						s.expire(k, time.Duration(1+r.IntN(20))*time.Millisecond)
					case 2:
						s.incr(k, 1)
					case 3:
						s.take(k, 6000, 3)
					case 4:
						clock.advance(10 * time.Microsecond)
						s.sweep(5)
					case 5:
						s.get(k)
					default:
						s.set(k, []byte("during"), time.Duration(r.IntN(3))*10*time.Millisecond, "")
					}
				}
			})
		}
		s.snapshot(func(c change) { queue = append(queue, queued{c, read, true}) })
		stop.Store(true)
		workers.Wait()

		// The copy hears of everything at the moment at which it happened.
		var then time.Time
		follower := newStore(1, func() time.Time { return then })
		switches := 0
		for i, q := range queue {
			then = q.at
			follower.apply(q.change)
			if i > 0 && q.snapshot != queue[i-1].snapshot {
				switches++
			}
		}
		then = clock.now()
		if got, want := storeDump(follower), storeDump(s); !maps.EqualFunc(got, want, func(a, b change) bool { return reflect.DeepEqual(a, b) }) {
			t.Fatalf("round %d: the copy has %d keys, the store %d, or they differ", round, len(got), len(want))
		}
		keys, size := s.stats()
		if k, b := follower.stats(); k != keys || b != size {
			t.Errorf("the copy counts %d keys, %d bytes, the store %d, %d", k, b, keys, size)
		}
		if switches < 10 {
			t.Errorf("nothing happened during the snapshot, so this proves nothing: %d switches", switches)
		}
	}
}

// ANCHOR_END: snapshot_test

// Between two batches, the key that comes next may be removed. The snapshot must not bring it back.
func TestSnapshotRevivesNothing(t *testing.T) {
	for range 50 {
		s, _ := storeNew(1 << 30)
		left := map[string]bool{}
		for _, k := range []string{"a", "b"} { // each of them is a whole batch
			s.set(k, make([]byte, snapshotBatch), 0, "")
		}
		s.onChange(func(c change) { delete(left, c.Key) })
		var deleter sync.WaitGroup
		s.snapshot(func(c change) {
			if len(left) == 0 {
				deleter.Go(func() { s.del("a"); s.del("b") })
				time.Sleep(2 * time.Millisecond) // until it waits for the lock
			}
			left[c.Key] = true
		})
		deleter.Wait()
		if len(left) > 0 {
			t.Fatalf("the copy still has %v", left)
		}
	}
}

func TestSnapshotLetsOthersIn(t *testing.T) {
	s, _ := storeNew(1 << 30)
	for i := range 100 {
		s.set(fmt.Sprint(i), make([]byte, snapshotBatch/4), 0, "")
	}
	var gotIn atomic.Bool
	calls, waited := 0, 0
	s.snapshot(func(change) {
		calls++
		if calls == 1 {
			go func() { s.ttl("1"); gotIn.Store(true) }()
		}
		if !gotIn.Load() {
			waited++
			time.Sleep(2 * time.Millisecond)
		}
		if calls < 4 && gotIn.Load() {
			t.Error("somebody got in while f was being called")
		}
	})
	// They get in after the first batch, or after a few if the machine is busy. Never only at the end.
	if waited > 50 {
		t.Errorf("somebody had to wait for %d of 100 keys", waited)
	}
}

// ANCHOR: memory_test

// TestMemoryEstimate compares stats with what Go's memory manager says.
func TestMemoryEstimate(t *testing.T) {
	for _, c := range []struct {
		keys, value int
		ttl         time.Duration
	}{
		// Among them the worst for us: values that are one byte too long for one of Go's sizes.
		{100_000, 0, 0}, {120_000, 10, 0}, {150_000, 10, time.Hour}, {200_000, 10, time.Hour},
		{100_000, 100, 0}, {100_000, 100, time.Hour}, {30_000, 1025, 0}, {30_000, 2000, time.Hour},
		{1000, 32_769, 0}, {1000, 100_000, time.Hour}, {50, 1 << 20, 0},
	} {
		before := storeHeap()
		s := newStore(1<<40, time.Now)
		value := make([]byte, c.value)
		for i := range c.keys {
			s.set(fmt.Sprintf("session:%08d", i), value, c.ttl, "")
		}
		used := storeHeap() - before
		_, estimate := s.stats()
		ratio := float64(used) / float64(estimate)
		t.Logf("%7d keys, %7d bytes each, ttl %-6v: %4d per key besides the bytes, used/estimate %.2f",
			c.keys, c.value, c.ttl, used/int64(c.keys)-int64(c.value)-16, ratio)
		if ratio < 0.8 || ratio > 1.3 {
			t.Errorf("%d keys with %d bytes: the estimate is %d, but Go uses %d", c.keys, c.value, estimate, used)
		}
	}
}

func storeHeap() int64 {
	runtime.GC()
	runtime.GC() // the second one finishes what the first one started to sweep
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return int64(m.HeapAlloc)
}

// ANCHOR_END: memory_test

func storeBenchmark(b *testing.B, ttl time.Duration, f func(s *store, key string)) {
	s := newStore(1<<40, time.Now)
	keys := make([]string, 100_000)
	for i := range keys {
		keys[i] = fmt.Sprintf("session:%08d", i)
		s.set(keys[i], make([]byte, 100), ttl, "")
	}
	b.ReportAllocs()
	i := 0
	for b.Loop() {
		f(s, keys[i*7919%len(keys)])
		i++
	}
}

func BenchmarkGet(b *testing.B) {
	storeBenchmark(b, 0, func(s *store, k string) { s.get(k) })
}

func BenchmarkSet(b *testing.B) {
	value := make([]byte, 100)
	storeBenchmark(b, 0, func(s *store, k string) { s.set(k, value, 0, "") })
}

func BenchmarkSetWithExpiry(b *testing.B) {
	value := make([]byte, 100)
	storeBenchmark(b, time.Hour, func(s *store, k string) { s.set(k, value, time.Hour, "") })
}

func BenchmarkTake(b *testing.B) {
	storeBenchmark(b, 0, func(s *store, k string) { s.take(k, 1e6, 1000) })
}
