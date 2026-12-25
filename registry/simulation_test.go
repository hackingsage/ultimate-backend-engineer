package main

import (
	"container/heap"
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"math/rand/v2"
	"runtime"
	"runtime/debug"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	raftGreet       = 200 * time.Millisecond
	raftPatienceMin = time.Second
	raftPatienceMax = 2 * time.Second

	// Once the trouble is over, everything must work again within this time. It includes up to 5 s in which late messages still
	// arrive, and a node that lost its disk, whose recovery needs a new leader.
	raftBound = 25 * time.Second

	raftDrift = 0.05
)

var (
	raftSeed  = flag.Int("raft.seed", 0, "begin with this seed")
	raftSeeds = flag.Int("raft.seeds", 1000, "run the simulation with this many seeds")
)

func init() { maxAppend = 300 } // about four entries, so that logs arrive in pieces

// ANCHOR: simulation

// raftSim runs a cluster in simulated time and without any real waiting. Everything random comes from the seed, so the same seed always
// gives the same story.
type raftSim struct {
	rng     *rand.Rand
	now     time.Duration // the true time, which no node knows
	events  simEvents
	counter int
	nodes   []*simNode

	// The surroundings.
	cut                   [5][5]bool // from, to
	delay                 time.Duration
	lost, twice, veryLate float64 // probabilities
	slowDisk              float64
	killed                float64       // at each step of saving and sending
	trouble               bool          // false: whatever trouble was planned doesn't happen any more
	scene                 time.Duration // until then, nothing disturbs a plan with several steps
	noEntries             bool          // all messages with entries are lost
	crowded               bool          // the nodes all lose their patience at nearly the same moment
	oneByOne              bool          // take new work only when the last is saved
	noAskFirst            bool          // whoever asks first is told yes at once

	// What really happened. No node knows this either.
	leaders     map[uint64]simLeader // by term
	truth       []entry              // everything that was ever confirmed. Entry 1 is truth[0]
	confirmedIn []uint64             // the term in which each of them was
	wiped       int                  // the node that lost its disk and doesn't count yet
	wipedAt     uint64               // how many entries were confirmed then
	history     []*op
	nextID      int
	count       simCount
	failure     string
}

// simNode is a node and what node.go does for it.
type simNode struct {
	config raftConfig
	r      *raft // nil while the node is down
	life   int   // goes up with each start
	offset time.Duration
	rate   float64 // its clock is offset + rate * the true time
	paused time.Duration
	dead   bool     // it never starts again
	disk   struct { // survives a kill, but not a wipe
		vote vote
		snap snapshot
		log  []entry
	}

	saving  []work // the first one is being saved
	list    []int  // the ids of all changes, in the order in which they were applied
	applied uint64
	term    uint64 // of the last one applied
	changes map[uint64]*op
	reads   map[uint64]*op
	checked uint64 // up to here, the confirmed part of the log was compared with the truth
}

// ANCHOR_END: simulation

type simLeader struct{ node, life int }

type simCount struct{ leaders, confirmed, reads, kills, wipes, recovered, snapshots int }

type simEvent struct {
	at    time.Duration
	order int
	do    func()
}

type simEvents []simEvent

func (h simEvents) Len() int { return len(h) }
func (h simEvents) Less(i, j int) bool {
	return h[i].at < h[j].at || h[i].at == h[j].at && h[i].order < h[j].order
}
func (h simEvents) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *simEvents) Push(x any)   { *h = append(*h, x.(simEvent)) }
func (h *simEvents) Pop() any {
	last := len(*h) - 1
	x := (*h)[last]
	*h = (*h)[:last]
	return x
}

func (s *raftSim) random() float64 {
	if s.crowded {
		return s.rng.Float64() / 20
	}
	return s.rng.Float64()
}

func (s *raftSim) chance(p float64) bool { return s.rng.Float64() < p }

func (s *raftSim) upTo(d time.Duration) time.Duration {
	return time.Duration(s.rng.Float64() * float64(d))
}

func (s *raftSim) after(d time.Duration, do func()) {
	s.counter++
	heap.Push(&s.events, simEvent{s.now + d, s.counter, do})
}

// plan is after for trouble.
func (s *raftSim) plan(d time.Duration, do func()) {
	s.after(d, func() {
		if s.trouble {
			do()
		}
	})
}

func (s *raftSim) fail(format string, args ...any) {
	if s.failure == "" {
		s.failure = fmt.Sprintf("after %v: ", s.now) + fmt.Sprintf(format, args...)
	}
}

// newRaftSim makes a cluster with empty folders. The nodes come up one after the other.
func newRaftSim(seed uint64, nodes int) *raftSim {
	s := &raftSim{
		rng: rand.New(rand.NewPCG(seed, 9)), delay: 5 * time.Millisecond,
		leaders: map[uint64]simLeader{}, wiped: nobody,
	}
	for i := range nodes {
		s.nodes = append(s.nodes, &simNode{
			rate: 1 - raftDrift + 2*raftDrift*s.rng.Float64(),
			config: raftConfig{
				Self: i, Nodes: nodes, Greet: raftGreet, PatienceMin: raftPatienceMin, PatienceMax: raftPatienceMax, Random: s.random,
			},
		})
		s.after(s.upTo(4*time.Second), func() { s.start(i) })
		s.tick(i)
	}
	s.client()
	return s
}

func (s *raftSim) start(i int) {
	n := s.nodes[i]
	if n.r != nil || n.dead {
		return
	}
	n.life++
	n.offset = s.upTo(1000 * time.Hour) // a machine can come back with its clock set differently
	n.list, n.applied, n.term = nil, n.disk.snap.Index, n.disk.snap.Term
	if n.applied > 0 {
		json.Unmarshal(n.disk.snap.Data, &n.list)
	}
	n.saving, n.checked = nil, 0
	n.changes, n.reads = map[uint64]*op{}, map[uint64]*op{}
	log := slices.DeleteFunc(slices.Clone(n.disk.log), func(e entry) bool { return e.Index <= n.disk.snap.Index })
	n.r = newRaft(n.config, n.disk.vote, n.disk.snap, log, n.clock(s.now))
	s.work(i)
}

func (n *simNode) clock(now time.Duration) time.Time {
	return time.Unix(1_700_000_000, 0).Add(n.offset + time.Duration(n.rate*float64(now)))
}

func (s *raftSim) stop(i int) {
	if s.nodes[i].r != nil {
		s.count.kills++
	}
	s.nodes[i].r = nil
}

// kill stops a node that will be started again, sometimes at once.
func (s *raftSim) kill(i int) {
	s.stop(i)
	pause := []time.Duration{10 * time.Millisecond, time.Second, 5 * time.Second}[s.rng.IntN(3)]
	s.after(s.upTo(pause), func() { s.start(i) })
}

// wipe takes a node's disk away. We promise to survive that for one node at a time: not a second one before the first counts again.
func (s *raftSim) wipe(i int) {
	if s.wiped != nobody {
		return
	}
	s.count.wipes++
	s.wiped, s.wipedAt = i, uint64(len(s.truth))
	s.stop(i)
	s.nodes[i].disk.vote, s.nodes[i].disk.snap, s.nodes[i].disk.log = vote{}, snapshot{}, nil
	s.after(s.upTo(2*time.Second), func() { s.start(i) })
}

// with calls do with node i's core, once the node is awake. If the node was stopped in the meantime, nothing happens.
func (s *raftSim) with(i int, do func(n *simNode)) {
	n := s.nodes[i]
	life := n.life
	var try func()
	try = func() {
		switch {
		case n.r == nil || n.life != life:
		case s.now < n.paused:
			s.after(n.paused-s.now+s.upTo(time.Millisecond), try)
		default:
			do(n)
			s.check(i)
		}
	}
	try()
}

func (s *raftSim) tick(i int) {
	if n := s.nodes[i]; n.r != nil && s.now >= n.paused {
		n.r.tick(n.clock(s.now))
		s.work(i)
		s.check(i)
	}
	s.after(30*time.Millisecond+s.upTo(40*time.Millisecond), func() { s.tick(i) })
}

// ANCHOR: node

// work does what node.go does: take the work, send what may go now, and save the rest, piece by piece.
func (s *raftSim) work(i int) {
	n := s.nodes[i]
	if n.r == nil || s.oneByOne && len(n.saving) > 0 {
		return
	}
	w := n.r.work()
	s.send(w.Now)
	if w.Vote == nil && w.Snapshot == nil && w.Entries == nil && w.After == nil && w.Confirmed == nil && w.Reads == nil {
		return
	}
	n.saving = append(n.saving, w)
	if len(n.saving) == 1 {
		s.save(i, 0)
	}
}

// save does one step of the first work in the queue. The node can be killed before every step, or be frozen there.
func (s *raftSim) save(i, step int) {
	n := s.nodes[i]
	w := n.saving[0]
	steps := []func(){
		func() {
			if w.Vote != nil {
				n.disk.vote = *w.Vote
				if i == s.wiped && w.Vote.State != recovering {
					// It may have helped to confirm everything there was. So it must have all of that again.
					has := n.disk.snap.Index
					for _, e := range n.disk.log {
						if e.Index == has+1 && e.Index <= uint64(len(s.truth)) && e.Term == s.truth[e.Index-1].Term {
							has++
						}
					}
					if has < s.wipedAt {
						s.fail("node %d counts again with %d entries, but %d were confirmed when it lost its disk", i, has, s.wipedAt)
					}
					s.wiped = nobody
					s.count.recovered++
				}
			}
		},
		func() {
			if w.Snapshot != nil {
				n.disk.snap = *w.Snapshot
			}
		},
		func() {
			if w.Snapshot != nil {
				n.disk.log = nil
			}
		},
		func() {
			if w.Entries != nil {
				from := w.Entries[0].Index
				n.disk.log = slices.DeleteFunc(n.disk.log, func(e entry) bool { return e.Index >= from })
				n.disk.log = append(n.disk.log, w.Entries...)
			}
		},
	}
	killed := s.killed
	if w.Vote != nil {
		killed *= 5 // these are the promises
	}
	if s.chance(killed) {
		s.stop(i)
		s.after(10*time.Millisecond, func() { s.start(i) }) // so soon that messages from before are still on their way
		return
	}
	if step == len(steps) {
		s.finish(i, w)
		return
	}
	steps[step]()
	if w.Vote == nil && w.Snapshot == nil && w.Entries == nil {
		s.save(i, step+1)
		return
	}
	d := s.upTo(time.Millisecond)
	if s.chance(s.slowDisk) {
		d = s.upTo(time.Second)
	}
	s.saveLater(i, step+1, d)
}

func (s *raftSim) saveLater(i, step int, d time.Duration) {
	life := s.nodes[i].life
	s.after(d, func() {
		if s.nodes[i].life == life {
			s.with(i, func(*simNode) { s.save(i, step) })
		}
	})
}

// finish does what may only happen after saving.
func (s *raftSim) finish(i int, w work) {
	n := s.nodes[i]
	n.r.saved(w)
	s.check(i)
	if s.chance(s.killed) { // while it sends
		s.send(w.After[:s.rng.IntN(len(w.After)+1)])
		s.kill(i)
		return
	}
	s.send(w.After)
	s.apply(n, w)
	if s.chance(0.02) {
		s.compact(i)
	}
	n.saving = n.saving[1:]
	if len(n.saving) > 0 {
		s.saveLater(i, 0, 0)
	}
	s.work(i)
}

// ANCHOR_END: node

func (s *raftSim) apply(n *simNode, w work) {
	if w.Snapshot != nil {
		s.count.snapshots++
		n.list = nil
		json.Unmarshal(w.Snapshot.Data, &n.list)
		n.applied, n.term = w.Snapshot.Index, w.Snapshot.Term
	}
	for _, e := range w.Confirmed {
		if e.Index != n.applied+1 || e.Index > uint64(len(s.truth)) || s.truth[e.Index-1].Term != e.Term {
			s.fail("node %d applied entry %d of term %d after entry %d", n.config.Self, e.Index, e.Term, n.applied)
			return
		}
		n.applied, n.term = e.Index, e.Term
		if e.Data != nil {
			var id int
			json.Unmarshal(e.Data, &id)
			n.list = append(n.list, id)
		}
		if o := n.changes[e.Index]; o != nil && o.term == e.Term {
			s.count.confirmed++
			o.end = s.moment()
		}
		delete(n.changes, e.Index)
	}
	for _, done := range w.Reads {
		o := n.reads[done.ID]
		delete(n.reads, done.ID)
		if !done.OK {
			continue
		}
		s.count.reads++
		if n.applied < done.Index || n.applied < o.needs {
			s.fail("a confirmed read at node %d saw %d entries, and %d were confirmed before it began", n.config.Self, n.applied, o.needs)
		}
		o.saw, o.end = slices.Clip(n.list), s.moment()
	}
}

// compact makes a snapshot, saves it, and drops the older log.
func (s *raftSim) compact(i int) {
	n := s.nodes[i]
	if n.applied <= n.disk.snap.Index {
		return
	}
	data, _ := json.Marshal(n.list)
	n.disk.snap = snapshot{Index: n.applied, Term: n.term, Data: data}
	if s.chance(0.5) { // a kill here must leave a log that can be read
		n.disk.log = slices.DeleteFunc(n.disk.log, func(e entry) bool { return e.Index <= n.applied })
	}
	n.r.compact(n.disk.snap)
}

// ANCHOR: network

func (s *raftSim) send(messages []message) {
	for _, m := range messages {
		if m.Kind == msgWould && s.noAskFirst {
			yes := message{Kind: msgIWould, From: m.To, To: m.From, Term: m.Term, State: member, Round: m.Round, Yes: true}
			s.after(0, func() { s.deliver(yes) })
			continue
		}
		copies := 1
		if s.chance(s.twice) {
			copies = 2
		}
		for range copies {
			if s.cut[m.From][m.To] || s.chance(s.lost) || s.noEntries && len(m.Entries) > 0 {
				continue
			}
			delay := s.upTo(s.delay) // different for each message, so they overtake each other
			if s.chance(s.veryLate) {
				delay = s.upTo(5 * time.Second)
			}
			s.after(delay, func() { s.deliver(m) })
		}
	}
}

func (s *raftSim) deliver(m message) {
	s.with(m.To, func(n *simNode) {
		n.r.receive(m, n.clock(s.now))
		s.work(m.To)
	})
}

// ANCHOR_END: network

// client makes changes and reads, at any node that believes it leads.
func (s *raftSim) client() {
	i := s.rng.IntN(len(s.nodes))
	for range s.nodes { // two may believe it
		if n := s.nodes[i]; n.r != nil && n.r.role == leading {
			break
		}
		i = (i + 1) % len(s.nodes)
	}
	s.call(i)
	s.after(s.upTo(300*time.Millisecond), s.client)
}

func (s *raftSim) call(i int) {
	s.with(i, func(n *simNode) {
		if s.chance(0.5) {
			if id, ok := n.r.read(n.clock(s.now)); ok {
				o := &op{begin: s.moment(), needs: uint64(len(s.truth))}
				n.reads[id] = o
				s.history = append(s.history, o)
			}
		} else {
			var data [][]byte
			for k := range 1 + s.rng.IntN(3) {
				d, _ := json.Marshal(s.nextID + k + 1)
				data = append(data, d)
			}
			if first, term, ok := n.r.propose(data, n.clock(s.now)); ok {
				for k := range data {
					s.nextID++
					o := &op{id: s.nextID, begin: s.moment(), term: term}
					n.changes[first+uint64(k)] = o
					s.history = append(s.history, o)
				}
			}
		}
		s.work(i)
	})
}

// moment numbers what happens, so that we know what came before what.
func (s *raftSim) moment() int {
	s.counter++
	return s.counter
}

// ANCHOR: check

// check compares node i with what really happened. It's called whenever something in the node may have changed.
func (s *raftSim) check(i int) {
	n := s.nodes[i]
	if n.r == nil {
		return
	}
	r := n.r
	if r.role == leading {
		now := simLeader{i, n.life}
		before, known := s.leaders[r.vote.Term]
		if known && before != now {
			s.fail("term %d had the leader %+v, and now %+v", r.vote.Term, before, now)
		}
		if !known {
			s.leaders[r.vote.Term] = now
			s.count.leaders++
			// Whoever leads in a later term has everything. An entry can be confirmed long after its own term, and votes can arrive
			// late: the leader of a term in between may lack it, and can't confirm anything any more.
			for k, e := range s.truth {
				if s.confirmedIn[k] < r.vote.Term && !r.has(e.Index, e.Term) {
					s.fail("node %d leads in term %d without entry %d, which was confirmed", i, r.vote.Term, e.Index)
				}
			}
		}
	}
	// What's confirmed is the same everywhere, and stays so for ever.
	if r.snap.Index > n.checked {
		n.checked = r.snap.Index
		if n.checked > uint64(len(s.truth)) || s.truth[n.checked-1].Term != r.snap.Term {
			s.fail("node %d has a snapshot up to entry %d, which isn't confirmed", i, n.checked)
			return
		}
	}
	for ; n.checked < r.confirmed; n.checked++ {
		e := r.from(n.checked + 1)[0]
		if n.checked == uint64(len(s.truth)) {
			s.truth = append(s.truth, e)
			s.confirmedIn = append(s.confirmedIn, r.vote.Term)
		} else if was := s.truth[n.checked]; was.Term != e.Term || string(was.Data) != string(e.Data) {
			s.fail("entry %d was confirmed as %s of term %d, and node %d has %s of term %d", e.Index, was.Data, was.Term, i, e.Data, e.Term)
		}
	}
}

// ANCHOR_END: check

// run lets time pass, until ready returns true. ready may be nil.
func (s *raftSim) run(d time.Duration, ready func() bool) {
	defer func() {
		if p := recover(); p != nil {
			s.fail("panic: %v\n%s", p, debug.Stack())
		}
	}()
	end := s.now + d
	for s.failure == "" && s.events[0].at <= end {
		ev := heap.Pop(&s.events).(simEvent)
		s.now = ev.at
		ev.do()
		if ready != nil && ready() {
			return
		}
	}
	s.now = end
}

// leader is the node that leads in the newest term, if it still does.
func (s *raftSim) leader() int {
	leader, term := nobody, uint64(0)
	for i, n := range s.nodes {
		if n.r != nil && n.r.role == leading && n.r.vote.Term > term {
			leader, term = i, n.r.vote.Term
		}
	}
	return leader
}

// ANCHOR: chaos

// disturb does something bad, or repairs something.
func (s *raftSim) disturb() {
	if s.now < s.scene {
		return
	}
	i := s.rng.IntN(len(s.nodes))
	if leader := s.leader(); leader != nobody && s.chance(0.4) {
		i = leader // the most interesting victim
	}
	switch s.rng.IntN(16) {
	case 0: // one direction between two nodes
		s.cut[i][s.rng.IntN(len(s.nodes))] = true
	case 1: // a node can't be heard any more
		for j := range s.nodes {
			s.cut[i][j] = true
		}
	case 2: // a node can't hear anybody
		for j := range s.nodes {
			s.cut[j][i] = true
		}
	case 3: // two groups
		var left [5]bool
		for j := range s.nodes {
			left[j] = s.chance(0.5)
		}
		for j := range s.nodes {
			for k := range s.nodes {
				s.cut[j][k] = left[j] != left[k]
			}
		}
	case 4, 5, 6: // the cables are fine again
		s.cut = [5][5]bool{}
	case 7, 8, 9:
		s.kill(i)
	case 10:
		s.nodes[i].paused = s.now + s.upTo(5*time.Second)
	case 11, 12:
		s.wipe(i)
	case 13: // the power fails everywhere. One disk may not survive it
		if s.chance(0.5) {
			s.wipe(i)
		}
		for j := range s.nodes {
			s.kill(j)
		}
	case 14, 15:
		if leader := s.leader(); leader != nobody {
			s.scene = s.now + 8*time.Second
			s.cut = [5][5]bool{}
			for j := range s.nodes {
				s.nodes[j].paused = 0
				s.start(j)
			}
			if s.chance(0.5) {
				s.wipeHelper(leader)
			} else {
				s.oldEntry(leader)
			}
		}
	}
}

// wipeHelper aims at what pure chance finds too rarely. The leader confirms changes with the help of one half only, and one of these
// helpers, whom everybody can reach, loses its disk. Whatever it does now, those who never got the changes mustn't win with its vote. Then
// the leader goes too, perhaps just when the helper has a part of the log again.
func (s *raftSim) wipeHelper(leader int) {
	others := slices.DeleteFunc(s.rng.Perm(len(s.nodes)), func(j int) bool { return j == leader })
	helper, half := others[0], len(s.nodes)/2
	far := others[len(others)-half:]
	for j := range s.nodes {
		for _, k := range far {
			if j != helper && !slices.Contains(far, j) {
				s.cut[j][k], s.cut[k][j] = true, true
			}
		}
	}
	at := s.upTo(2 * time.Second)
	s.plan(at, func() { s.wipe(helper) })
	at += s.upTo(5 * time.Second)
	s.plan(at, func() { s.cut = [5][5]bool{} })
	at += s.upTo(3 * time.Second)
	s.plan(at, func() { s.kill(leader) })
}

// oldEntry aims at the second rare thing, an entry of an old term that a later leader finds at the end of its log. Three leaders in a row live
// only a short time. What the first two put into their logs reaches nobody. The third one is the first again, and may just begin to copy its old
// entries. Then the second comes back.
func (s *raftSim) oldEntry(first int) {
	s.noEntries = true
	s.plan(s.upTo(time.Second), func() {
		s.stop(first)
		s.whenLed(func(second int) {
			s.stop(second)
			s.start(first)
			s.noEntries = false
			s.whenLed(func(third int) {
				s.plan(s.upTo(500*time.Millisecond), func() {
					s.stop(third)
					s.start(second)
					s.plan(5*time.Second, func() { s.start(third) })
				})
			})
		})
	})
}

// whenLed waits until there's a leader.
func (s *raftSim) whenLed(do func(leader int)) {
	if leader := s.leader(); leader != nobody {
		do(leader)
		return
	}
	s.plan(20*time.Millisecond, func() { s.whenLed(do) })
}

// ANCHOR_END: chaos

type raftResult struct {
	failure string
	settled time.Duration
	count   simCount
	history []*op
}

// ANCHOR: story

// runRaft is one story: a first start, 40 seconds of trouble that may begin in the middle of it, and then a quiet time in which everything
// must work again.
func runRaft(seed uint64, noAskFirst bool) (result raftResult) {
	s := newRaftSim(seed, 3+2*int(seed%2))
	defer func() { result.failure, result.count, result.history = s.failure, s.count, s.history }()
	s.noAskFirst = noAskFirst
	s.oneByOne = s.chance(0.5)
	if s.chance(0.5) {
		s.run(8*time.Second, nil)
	}

	s.delay = s.upTo(200 * time.Millisecond)
	s.lost, s.twice, s.veryLate = 0.3*s.rng.Float64(), 0.2, 0.2*s.rng.Float64()
	s.slowDisk, s.killed = 0.2*s.rng.Float64(), 0.02*s.rng.Float64()*s.rng.Float64()
	s.trouble, s.crowded = true, s.chance(0.5)
	for begin := s.now; s.now < begin+40*time.Second; {
		s.run(s.upTo(2*time.Second), nil)
		if s.failure == "" {
			s.disturb()
		}
	}

	s.trouble, s.crowded, s.noEntries, s.cut = false, false, false, [5][5]bool{}
	s.delay, s.lost, s.twice, s.veryLate, s.slowDisk, s.killed = 5*time.Millisecond, 0, 0, 0, 0, 0
	// Some nodes stay dead, but never a majority, and only if all others have a disk that counts. A recovery needs everybody.
	dead := s.rng.Perm(len(s.nodes))[:s.rng.IntN(len(s.nodes)/2+1)]
	for i, n := range s.nodes {
		if n.disk.vote.State != member && !slices.Contains(dead, i) {
			dead = nil
		}
	}
	for i, n := range s.nodes {
		n.paused = 0
		if slices.Contains(dead, i) {
			n.dead = true
			s.stop(i)
		}
		s.start(i)
	}
	result.settled = s.works()
	return result
}

// works checks that a leader comes and stays, that changes and reads work, and that everybody gets everything.
func (s *raftSim) works() time.Duration {
	begin, first := s.now, s.moment()
	works := func() bool {
		leader := s.leader()
		if leader == nobody {
			return false
		}
		for _, n := range s.nodes {
			if !n.dead && (n.r == nil || n.r.vote.State != member || n.r.leaderNode != leader) {
				return false
			}
		}
		var change, read bool
		for _, o := range s.history[max(0, len(s.history)-20):] {
			if o.begin > first && o.end > 0 {
				change, read = change || o.id > 0, read || o.id == 0
			}
		}
		return change && read
	}
	s.run(raftBound, works)
	settled := s.now - begin
	if s.failure == "" && settled >= raftBound {
		states := ""
		for i, n := range s.nodes {
			if n.r != nil {
				states += fmt.Sprintf("\n%d: role %d, vote %+v, last %d, %s", i, n.r.role, n.r.vote, n.r.last(), n.r.waiting())
			}
		}
		s.fail("the trouble has been over for %v, but not everything works%s", raftBound, states)
	}

	// Once the last late messages have arrived, the leader stays, and everybody gets everything.
	s.run(max(0, begin+7*time.Second-s.now), nil)
	s.run(raftBound, works)
	leader, leaders := s.leader(), s.count.leaders
	want := uint64(len(s.truth))
	s.run(5*time.Second, nil)
	for i, n := range s.nodes {
		if n.r != nil && n.applied < want {
			s.fail("node %d has %d entries, and %d were confirmed 5 s ago", i, n.applied, want)
		}
	}
	if s.leader() != leader || s.count.leaders != leaders {
		s.fail("node %d led, and nothing was wrong with it, but now it's %d", leader, s.leader())
	}
	return settled
}

// ANCHOR_END: story

// runRafts runs many stories at once. It returns the first seed that failed, or -1.
func runRafts(first, count int, noAskFirst bool) (results []raftResult, failed int) {
	defer debug.SetGCPercent(debug.SetGCPercent(1000)) // there's much garbage and little memory in use
	results = make([]raftResult, count)
	var next, stop atomic.Int64
	stop.Store(int64(count))
	var wg sync.WaitGroup
	for range runtime.GOMAXPROCS(0) {
		wg.Go(func() {
			for i := next.Add(1) - 1; i < stop.Load(); i = next.Add(1) - 1 {
				r := runRaft(uint64(first)+uint64(i), noAskFirst)
				if r.failure == "" {
					if err := checkOrder(r.history); err != nil {
						r.failure = err.Error()
					}
				}
				r.history = nil
				results[i] = r
				if r.failure != "" {
					stop.Store(0) // those with lower seeds are already running, and will finish
				}
			}
		})
	}
	wg.Wait()
	i := slices.IndexFunc(results, func(r raftResult) bool { return r.failure != "" })
	if i < 0 {
		return results, -1
	}
	return results, first + i
}

func TestSimulation(t *testing.T) {
	results, failed := runRafts(*raftSeed, *raftSeeds, false)
	if failed >= 0 {
		t.Fatalf("seed %d: %s\nrepeat it with: go test -run TestSimulation . -args \"-raft.seed=%d\" \"-raft.seeds=1\"",
			failed, results[failed-*raftSeed].failure, failed)
	}
	var settled []time.Duration
	var c simCount
	for _, r := range results {
		settled = append(settled, r.settled)
		c.leaders += r.count.leaders
		c.confirmed += r.count.confirmed
		c.reads += r.count.reads
		c.kills += r.count.kills
		c.wipes += r.count.wipes
		c.recovered += r.count.recovered
		c.snapshots += r.count.snapshots
	}
	slices.Sort(settled)
	t.Logf("%d stories: %d leaders, %d changes and %d reads confirmed, %d kills, %d lost disks and %d recoveries, %d snapshots sent",
		len(results), c.leaders, c.confirmed, c.reads, c.kills, c.wipes, c.recovered, c.snapshots)
	t.Logf("everything works again after the trouble: median %v, longest %v", settled[len(settled)/2], settled[len(settled)-1])
}

// Asking first only saves healthy leaders some trouble. Nothing may rely on it.
func TestSimulationWithoutAskingFirst(t *testing.T) {
	if results, failed := runRafts(*raftSeed, *raftSeeds/4+1, true); failed >= 0 {
		t.Fatalf("seed %d: %s", failed, results[failed-*raftSeed].failure)
	}
}

// ANCHOR: linearizable

// op is a change or a confirmed read, as its caller sees it.
type op struct {
	id         int // of the change. 0: it's a read
	begin, end int // moments. An end of 0: the caller never got an answer
	saw        []int

	// Only for the simulation.
	term, needs uint64
}

// checkOrder says whether there's one order of all changes and reads that explains what every caller saw: whatever ended before
// something else began must also come before it in that order.
//
// This is easy here, because a read shows all changes in their order. So the longest read has the order of the changes,
// and every read has its place behind the last change that it saw.
func checkOrder(history []*op) error {
	var order []int
	for _, o := range history {
		if len(o.saw) > len(order) {
			order = o.saw
		}
	}
	place := map[int]int{}
	for i, id := range order {
		if place[id] != 0 {
			return fmt.Errorf("change %d happened twice", id)
		}
		place[id] = 2 * (i + 1)
	}
	type moment struct{ at, place int }
	var begins, ends []moment
	for _, o := range history {
		p := place[o.id]
		if o.id == 0 {
			if !slices.Equal(o.saw, order[:len(o.saw)]) {
				return fmt.Errorf("one read saw %v, and another %v", o.saw, order)
			}
			p = 2*len(o.saw) + 1
		} else if p == 0 {
			p = math.MaxInt // nobody saw it. It comes last
		}
		if o.id != 0 || o.end != 0 {
			begins = append(begins, moment{o.begin, p})
		}
		if o.end != 0 {
			ends = append(ends, moment{o.end, p})
		}
	}
	byTime := func(a, b moment) int { return a.at - b.at }
	slices.SortFunc(begins, byTime)
	slices.SortFunc(ends, byTime)
	highest := 0 // the last place of everything that has ended
	for _, b := range begins {
		for len(ends) > 0 && ends[0].at < b.at {
			highest = max(highest, ends[0].place)
			ends = ends[1:]
		}
		if b.place < highest {
			return fmt.Errorf("what began at moment %d has place %d, but something at place %d had already ended", b.at, b.place, highest)
		}
	}
	return nil
}

// ANCHOR_END: linearizable

func TestLinearizable(t *testing.T) {
	change := func(id, begin, end int) *op { return &op{id: id, begin: begin, end: end} }
	read := func(begin, end int, saw ...int) *op { return &op{begin: begin, end: end, saw: saw} }
	for _, c := range []struct {
		name    string
		history []*op
		ok      bool
	}{
		{"one after the other", []*op{change(1, 1, 2), read(3, 4, 1), change(2, 5, 6), read(7, 8, 1, 2)}, true},
		{"at the same time, either order", []*op{change(1, 1, 5), change(2, 2, 6), read(3, 4, 2), read(7, 8, 2, 1)}, true},
		{"a change without an answer may have happened", []*op{change(1, 1, 0), read(2, 3), read(4, 5, 1)}, true},
		{"or not", []*op{change(1, 1, 0), read(2, 3)}, true},
		{"an old read", []*op{change(1, 1, 2), read(3, 4)}, false},
		{"back in time", []*op{change(1, 1, 9), read(2, 3, 1), read(4, 5)}, false},
		{"two orders", []*op{change(1, 1, 9), change(2, 1, 9), read(2, 3, 1), read(2, 3, 2)}, false},
		{"the wrong order", []*op{change(1, 1, 2), change(2, 3, 4), read(5, 6, 2, 1)}, false},
		{"a lost change", []*op{change(1, 1, 2), change(2, 3, 4), read(5, 6, 2)}, false},
		{"twice", []*op{change(1, 1, 2), read(3, 4, 1, 1)}, false},
		{"seen before it was made", []*op{read(1, 2, 1), change(1, 3, 4)}, false},
	} {
		if err := checkOrder(c.history); (err == nil) != c.ok {
			t.Errorf("%s: got %v", c.name, err)
		}
	}
	// TestSimulation does this for all of its histories. Here we only see that there's something in them.
	r := runRaft(uint64(*raftSeed), false)
	reads := map[bool]int{}
	for _, o := range r.history {
		reads[o.id == 0 && o.end > 0]++
	}
	if err := checkOrder(r.history); err != nil || r.failure != "" || reads[true] < 10 || reads[false] < 10 {
		t.Errorf("a history with %v answered reads: %v %s", reads, err, r.failure)
	}
}
