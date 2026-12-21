package main

import (
	"errors"
	"sync"
	"time"
)

const (
	greetEvery = 200 * time.Millisecond
	leaseTime  = time.Second
	patience   = 2 * time.Second
	// A copy whose leader went quiet stands for election after two to a few seconds. If the last word about its data is
	// older than this, the data is too, and a cache may forget but it must not tell old stories.
	tooOld = 10 * time.Second
)

// ANCHOR: clock

// clock is the time for everything about elections. It never jumps: when somebody corrects the computer's clock, an ordinary
// time.Now would stretch a lease by as much. Go's times do carry a second, steady clock along, but lose it on the way
// through the network and back. So this one is built from the steady clock alone.
//
// One thing it can't do: on some systems, the steady clock stands still while the whole computer sleeps. A leader that wakes
// up may then believe in its old lease until the first message from the others. Don't let a machine with a node on it sleep.
var clock = func() func() time.Time {
	start := time.Now()
	return func() time.Time { return start.Round(0).Add(time.Since(start)) }
}()

// ANCHOR_END: clock

// shard is one part of the keys, as one node sees it.
type shard struct {
	id    int
	store *store // nil if this node is neither the shard's home nor its copy

	mu       sync.Mutex
	election *election
	leads    uint64 // the epoch in which we lead and are ready to serve, or 0

	// Where our data comes from, if we aren't the leader.
	dataEpoch uint64    // the leader's epoch that it belongs to, or 0 while it isn't complete
	lastWord  time.Time // when that leader last told us something about it
	lastGreet time.Time // when a leader last greeted us
	source    *source   // the connection that may change our data
	feed      *feed     // changes for our copy, if we are the leader
}

var errNoLeader = errors.New("no node is in charge of this key right now")

// ANCHOR: lead

// lead reports whether we may answer for this shard at this very moment, and prepares us if we have just been elected.
func (s *shard) lead(now time.Time) (epoch uint64, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.leadLocked(now)
}

func (s *shard) leadLocked(now time.Time) (epoch uint64, ok bool) {
	epoch, previous, ok := s.election.leading(now)
	if !ok || s.store == nil {
		return 0, false
	}
	if s.leads != epoch {
		// We are new. Is our data as good as what the last leader had? A node that was cut off for an hour and comes
		// back can win an election, and its data is an hour old.
		complete := s.dataEpoch >= previous
		recent := now.Sub(s.lastWord) < tooOld && s.lastGreet.Sub(s.lastWord) < leaseTime
		if !complete || !recent && previous > 0 {
			s.store.clear()
		}
		s.leads, s.dataEpoch, s.source = epoch, epoch, nil
		s.feed.start(epoch, s.store)
	}
	s.lastWord, s.lastGreet = now, now // the leader's own data is as recent as it gets
	return epoch, true
}

// ANCHOR_END: lead

// follow makes from the only one who may change our data. It refuses a leader that has been replaced.
func (s *shard) follow(from *source, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, known, _ := s.election.leader()
	if s.store == nil || from.epoch < known || s.source != nil && s.source.epoch > from.epoch || s.leads >= from.epoch {
		return false
	}
	if s.leads > 0 {
		s.leads = 0
		s.feed.stop()
	}
	s.source, s.dataEpoch = from, 0
	s.store.clear()
	return true
}

// ANCHOR: receive

// receive takes what the leader sends. It returns false if this leader isn't ours any more.
func (s *shard) receive(from *source, f dataFrame, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.source != from {
		return false
	}
	for _, c := range f.Changes {
		s.store.apply(c)
	}
	if f.Complete {
		s.dataEpoch = from.epoch
	}
	s.lastWord = now
	return true
}

// ANCHOR_END: receive

// source is a leader's connection to its copy, seen from the copy.
type source struct{ epoch uint64 }

// ANCHOR: feed

// feed holds the changes that the copy hasn't got yet. The leader never waits for the copy, so there has to be a limit:
// a copy that falls too far behind starts again from the beginning.
type feed struct {
	limit int64

	mu      sync.Mutex
	epoch   uint64 // 0: we don't lead
	store   *store
	changes []change
	bytes   int64
	behind  bool
	more    chan struct{} // has something in it when there's news
}

func newFeed(limit int64) *feed { return &feed{limit: limit, more: make(chan struct{}, 1)} }

func (f *feed) start(epoch uint64, s *store) {
	f.mu.Lock()
	f.epoch, f.store = epoch, s
	f.changes, f.bytes, f.behind = nil, 0, true // until the first snapshot
	f.mu.Unlock()
	s.onChange(f.add)
	f.wake()
}

func (f *feed) stop() {
	f.mu.Lock()
	s := f.store
	f.epoch, f.store, f.changes, f.bytes, f.behind = 0, nil, nil, 0, true
	f.mu.Unlock()
	if s != nil {
		s.onChange(nil)
	}
	f.wake()
}

func (f *feed) add(c change) {
	f.mu.Lock()
	if !f.behind {
		f.changes = append(f.changes, c)
		f.bytes += int64(len(c.Key) + len(c.Value) + 64)
		if f.bytes > f.limit {
			f.changes, f.bytes, f.behind = nil, 0, true
		}
	}
	f.mu.Unlock()
	f.wake()
}

func (f *feed) wake() {
	select {
	case f.more <- struct{}{}:
	default:
	}
}

// ANCHOR_END: feed

// begin fills the feed with everything there is, in the background, and closes done when that's over. New changes line up
// in the right order, because the store calls add for both with its own lock held.
func (f *feed) begin(epoch uint64) (done chan struct{}, ok bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.epoch != epoch {
		return nil, false
	}
	f.changes, f.bytes, f.behind = nil, 0, false
	s := f.store
	done = make(chan struct{})
	go func() {
		s.snapshot(f.add)
		close(done)
		f.wake()
	}()
	return done, true
}

// take returns what's waiting. ok is false if the copy must start again, or if we don't lead in this epoch any more.
func (f *feed) take(epoch uint64) (changes []change, ok bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.epoch != epoch || f.behind {
		return nil, false
	}
	changes, f.changes, f.bytes = f.changes, nil, 0
	return changes, true
}

func (f *feed) leads() uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.epoch
}
