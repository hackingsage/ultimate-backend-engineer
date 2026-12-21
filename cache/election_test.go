package main

import (
	"container/heap"
	"errors"
	"flag"
	"fmt"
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
	electionGreetEvery = 200 * time.Millisecond
	electionLease      = time.Second
	electionPatience   = 2 * time.Second

	// Once the network is fine, there must be a leader within this time, and it must stay. It includes up to 5 s in
	// which late messages from before still arrive, such as greetings from a leader that is dead by now.
	electionBound = 10 * time.Second

	electionDrift = 0.05
)

var (
	electionSeed  = flag.Int("election.seed", -1, "run the simulation with this seed only")
	electionSeeds = flag.Int("election.seeds", 500, "run the simulation with this many seeds")
)

// ANCHOR: demonstration

// loneNode decides alone. A leader stays one until somebody tells it otherwise, and a copy takes over when it hasn't
// heard from the leader for 2 seconds.
type loneNode struct {
	leads   bool
	heard   time.Duration
	counter int
}

func (n *loneNode) incr(now time.Duration) (counter int, ok bool) {
	if !n.leads && now-n.heard < electionPatience {
		return 0, false
	}
	n.leads = true
	n.counter++
	return n.counter, true
}

func TestTwoLeadersWithoutVotes(t *testing.T) {
	leader, copy := &loneNode{leads: true}, &loneNode{}

	// Second 1: all is well. The leader counts to 1, and its greeting and the change reach the copy.
	leader.incr(1 * time.Second)
	copy.heard, copy.counter = 1*time.Second, leader.counter
	if _, ok := copy.incr(2 * time.Second); ok {
		t.Fatal("the copy took over from a leader that it had just heard from")
	}

	// Second 2: somebody pulls the cable between the two. Both still run, and each still has clients.
	a, okA := leader.incr(4 * time.Second)
	b, okB := copy.incr(4 * time.Second)
	if !okA || !okB || a != 2 || b != 2 {
		t.Fatalf("the leader said %d, %v and the copy %d, %v. Want two leaders that both count to 2", a, okA, b, okB)
	}
	t.Log("three clients have counted, and the last two were both told 2")
}

// ANCHOR_END: demonstration

// ANCHOR: simulation

// electionSim runs the elections of one shard on several nodes, in simulated time and without any real waiting.
// Everything random comes from the seed, so the same seed always gives the same story.
type electionSim struct {
	rng     *rand.Rand
	now     time.Duration // the true time, which no node knows
	events  electionEvents
	counter int
	nodes   []*electionNode
	holders [2]int

	// The network.
	cut                   [5][5]bool // from, to
	delay                 time.Duration
	lost, twice, veryLate float64 // probabilities
	saveFails             float64

	// What really happened. No node knows this either.
	leader    int
	led       map[uint64]electionLeader
	newest    uint64            // the newest epoch with a leader
	confirmed map[uint64][]bool // who has confirmed a greeting of this epoch
	upheld    uint64            // the newest epoch whose greetings a majority has confirmed
	tooHigh   int               // leaders whose previous was higher than any leader's epoch
	failure   string
}

// ANCHOR_END: simulation

type electionLeader struct {
	node, life int
	previous   uint64
}

type electionNode struct {
	config electionConfig
	e      *election // nil while the node is down
	saved  ballot
	life   int           // goes up with each start
	offset time.Duration // its clock is offset + rate * the true time
	rate   float64
	paused time.Duration // until then
}

func (n *electionNode) clock(now time.Duration) time.Time {
	return time.Unix(1_700_000_000, 0).Add(n.offset + time.Duration(n.rate*float64(now)))
}

type electionEvent struct {
	at    time.Duration
	order int
	do    func()
}

type electionEvents []electionEvent

func (h electionEvents) Len() int { return len(h) }
func (h electionEvents) Less(i, j int) bool {
	return h[i].at < h[j].at || h[i].at == h[j].at && h[i].order < h[j].order
}
func (h electionEvents) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *electionEvents) Push(x any)   { *h = append(*h, x.(electionEvent)) }
func (h *electionEvents) Pop() any {
	last := len(*h) - 1
	x := (*h)[last]
	*h = (*h)[:last]
	return x
}

// newElectionSim starts all nodes. A drift of 0.05 means clocks that are up to 5% too fast or too slow.
func newElectionSim(seed uint64, nodes int, drift float64) *electionSim {
	s := &electionSim{
		rng:       rand.New(rand.NewPCG(seed, 4)),
		leader:    nobody,
		led:       map[uint64]electionLeader{},
		confirmed: map[uint64][]bool{},
		delay:     5 * time.Millisecond,
	}
	home := s.rng.IntN(nodes)
	s.holders = [2]int{home, (home + 1) % nodes}
	for i := range nodes {
		n := &electionNode{rate: 1 - drift + 2*drift*s.rng.Float64()}
		if s.chance(0.5) { // the extremes find more
			n.rate = 1 - drift + 2*drift*float64(s.rng.IntN(2))
		}
		n.config = electionConfig{
			Self: i, Nodes: nodes, Candidate: slices.Contains(s.holders[:], i),
			GreetEvery: electionGreetEvery, Lease: electionLease, Patience: electionPatience,
			Random: s.rng.Float64,
			Save: func(b ballot) error {
				failed := s.chance(s.saveFails)
				if !failed || s.chance(0.5) { // after an error, it may be on the disk or not
					n.saved = b
				}
				if failed {
					return errors.New("disk full")
				}
				return nil
			},
		}
		s.nodes = append(s.nodes, n)
		s.start(i)
		s.tick(i)
	}
	return s
}

func (s *electionSim) chance(p float64) bool { return s.rng.Float64() < p }

// upTo returns a random duration.
func (s *electionSim) upTo(d time.Duration) time.Duration {
	return time.Duration(s.rng.Float64() * float64(d))
}

func (s *electionSim) after(d time.Duration, do func()) {
	s.counter++
	heap.Push(&s.events, electionEvent{s.now + d, s.counter, do})
}

func (s *electionSim) start(i int) {
	n := s.nodes[i]
	n.life++
	n.offset = s.upTo(1000 * time.Hour) // a machine can come back with its clock set differently
	n.e = newElection(n.config, n.saved, n.clock(s.now))
}

func (s *electionSim) stop(i int) { s.nodes[i].e = nil }

func (s *electionSim) tick(i int) {
	n := s.nodes[i]
	if n.e != nil && s.now >= n.paused {
		s.send(n.e.tick(n.clock(s.now)))
	}
	s.after(30*time.Millisecond+s.upTo(40*time.Millisecond), func() { s.tick(i) })
}

// ANCHOR: network

func (s *electionSim) send(messages []message) {
	for _, m := range messages {
		if m.Kind == "confirm" {
			s.sawConfirm(m)
		}
		copies := 1
		if s.chance(s.twice) {
			copies = 2
		}
		for range copies {
			if s.cut[m.From][m.To] || s.chance(s.lost) {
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

func (s *electionSim) deliver(m message) {
	n := s.nodes[m.To]
	if n.e == nil {
		return
	}
	if s.now < n.paused { // it's waiting for the node when that wakes up
		s.after(n.paused-s.now+s.upTo(time.Millisecond), func() { s.deliver(m) })
		return
	}
	s.send(n.e.receive(m, n.clock(s.now)))
}

// ANCHOR_END: network

// run lets time pass, and checks after every event.
func (s *electionSim) run(d time.Duration, each func()) {
	end := s.now + d
	for s.failure == "" && s.events[0].at <= end {
		ev := heap.Pop(&s.events).(electionEvent)
		s.now = ev.at
		ev.do()
		s.check()
		if each != nil {
			each()
		}
	}
	s.now = end
}

func (s *electionSim) fail(format string, args ...any) {
	if s.failure == "" {
		s.failure = fmt.Sprintf("after %v: ", s.now) + fmt.Sprintf(format, args...)
	}
}

// ANCHOR: check

// check compares all nodes at the same true moment. A paused node counts too: it could wake up and answer right now.
// Looking after every event is enough, because nobody becomes a leader just by waiting.
func (s *electionSim) check() {
	s.leader = nobody
	for i, n := range s.nodes {
		if n.e == nil {
			continue
		}
		epoch, previous, ok := n.e.leading(n.clock(s.now))
		if !ok {
			continue
		}
		if s.leader != nobody {
			s.fail("nodes %d and %d both lead", s.leader, i)
		}
		s.leader = i
		now := electionLeader{i, n.life, previous}
		if before, known := s.led[epoch]; known {
			if before != now {
				s.fail("epoch %d had the leader %+v, and now %+v", epoch, before, now)
			}
			continue
		}
		if epoch < s.newest {
			s.fail("epoch %d begins after epoch %d", epoch, s.newest)
		}
		if previous < s.upheld || previous >= epoch {
			s.fail("epoch %d says that %d was before it, but it was at least %d", epoch, previous, s.upheld)
		}
		if previous > s.newest {
			s.tooHigh++
		}
		s.led[epoch] = now
		s.newest = max(s.newest, epoch)
	}
}

// sawConfirm keeps the truth about who has confirmed which leader, also when the nodes forget it.
func (s *electionSim) sawConfirm(m message) {
	who := s.confirmed[m.Epoch]
	if who == nil {
		who = make([]bool, len(s.nodes))
		s.confirmed[m.Epoch] = who
	}
	who[m.From], who[m.To] = true, true // the leader is behind itself
	n := 0
	for _, yes := range who {
		if yes {
			n++
		}
	}
	if n > len(s.nodes)/2 {
		s.upheld = max(s.upheld, m.Epoch)
	}
}

// ANCHOR_END: check

// ANCHOR: chaos

// disturb does something bad, or repairs something.
func (s *electionSim) disturb() {
	i := s.rng.IntN(len(s.nodes))
	if s.leader != nobody && s.chance(0.5) {
		i = s.leader // the most interesting victim
	}
	n := s.nodes[i]
	switch s.rng.IntN(12) {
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
	case 4, 5: // the cables are fine again
		s.cut = [5][5]bool{}
	case 6: // a restart, sometimes a very quick one
		s.stop(i)
		s.start(i)
	case 7, 8:
		if n.e == nil {
			s.start(i)
		} else {
			s.stop(i)
		}
	case 9:
		n.paused = s.now + s.upTo(5*time.Second)
	case 10, 11:
		// The worst moment, which pure chance finds too rarely: the two holders lose each other, and just before the
		// copy asks for votes, the other nodes restart and forget whom they supported.
		a, b := s.holders[0], s.holders[1]
		s.cut = [5][5]bool{}
		s.cut[a][b], s.cut[b][a] = true, true
		s.after(s.upTo(2*electionPatience), func() {
			for j := range s.nodes {
				if j != a && j != b {
					s.stop(j)
					s.start(j)
				}
			}
		})
	}
}

// ANCHOR_END: chaos

type electionResult struct {
	failure            string
	settled, takeover  time.Duration
	elections, tooHigh int
}

// ANCHOR: story

// runElection is one story: a minute of trouble, then a quiet time with a majority alive, and then the leader dies.
func runElection(seed uint64, drift float64) (r electionResult) {
	s := newElectionSim(seed, 3+2*int(seed%2), drift)
	defer func() { r.failure, r.elections, r.tooHigh = s.failure, len(s.led), s.tooHigh }()

	s.delay = s.upTo(200 * time.Millisecond)
	s.lost, s.twice, s.veryLate, s.saveFails = 0.4*s.rng.Float64(), 0.2, 0.3*s.rng.Float64(), 0.02
	for begin := s.now; s.now < begin+time.Minute; {
		s.run(s.upTo(3*time.Second), nil)
		s.disturb()
	}

	// Some nodes stay dead, but never a majority, and never both that hold the data.
	s.cut = [5][5]bool{}
	s.delay, s.lost, s.twice, s.veryLate, s.saveFails = 5*time.Millisecond, 0, 0, 0, 0
	dead := s.rng.Perm(len(s.nodes))[:s.rng.IntN(len(s.nodes)/2+1)]
	if slices.Contains(dead, s.holders[0]) && slices.Contains(dead, s.holders[1]) {
		dead = nil
	}
	for i, n := range s.nodes {
		n.paused = 0
		if slices.Contains(dead, i) {
			s.stop(i)
		} else if n.e == nil {
			s.start(i)
		}
	}
	begin := s.now
	leader := nobody
	s.run(electionBound+10*time.Second, func() {
		if s.leader != leader {
			leader, r.settled = s.leader, s.now-begin
		}
		if s.now-begin > electionBound && (leader == nobody || r.settled > electionBound) {
			s.fail("the network has been fine for %v, but there's no lasting leader", s.now-begin)
		}
	})

	if len(dead) > 0 || s.failure != "" {
		return r
	}
	s.stop(leader)
	begin = s.now
	s.run(electionBound, func() {
		if r.takeover == 0 && s.leader != nobody {
			r.takeover = s.now - begin
		}
	})
	if r.takeover == 0 {
		s.fail("nobody took over from a dead leader")
	}
	return r
}

// ANCHOR_END: story

// runElections runs many stories at once. It returns the first seed that failed, or -1.
func runElections(first, count int, drift float64) (results []electionResult, failed int) {
	defer debug.SetGCPercent(debug.SetGCPercent(2000)) // there's much garbage and little memory in use
	results = make([]electionResult, count)
	var next, stop atomic.Int64
	stop.Store(int64(count))
	var wg sync.WaitGroup
	for range runtime.GOMAXPROCS(0) {
		wg.Go(func() {
			for i := next.Add(1) - 1; i < stop.Load(); i = next.Add(1) - 1 {
				results[i] = runElection(uint64(first)+uint64(i), drift)
				if results[i].failure != "" {
					stop.Store(0) // those with lower seeds are already running, and will finish
				}
			}
		})
	}
	wg.Wait()
	i := slices.IndexFunc(results, func(r electionResult) bool { return r.failure != "" })
	if i < 0 {
		return results, -1
	}
	return results, first + i
}

func TestElectionSimulation(t *testing.T) {
	first, count := 0, *electionSeeds
	if *electionSeed >= 0 {
		first, count = *electionSeed, 1
	}
	results, failed := runElections(first, count, electionDrift)
	if failed >= 0 {
		t.Fatalf("seed %d: %s\nrepeat it with: go test -run TestElectionSimulation -election.seed=%d .",
			failed, results[failed-first].failure, failed)
	}
	var settled, takeover []time.Duration
	elections, tooHigh := 0, 0
	for _, r := range results {
		elections += r.elections
		tooHigh += r.tooHigh
		settled = append(settled, r.settled)
		if r.takeover > 0 {
			takeover = append(takeover, r.takeover)
		}
	}
	slices.Sort(settled)
	slices.Sort(takeover)
	t.Logf("%d stories with %d leaders, of which %d threw their data away without need", count, elections, tooHigh)
	t.Logf("a lasting leader after the trouble: median %v, longest %v", settled[len(settled)/2], settled[len(settled)-1])
	if len(takeover) > 0 {
		t.Logf("%d takeovers from a dead leader: median %v, longest %v", len(takeover), takeover[len(takeover)/2], takeover[len(takeover)-1])
	}
}

// A slow leader's lease lasts longer, and a fast voter's patience ends earlier. With 1 s and 2 s, that only becomes a
// problem when one clock runs more than twice as fast as another. A third too slow and a third too fast is just that.
func TestElectionSurvivesBadClocks(t *testing.T) {
	if results, failed := runElections(0, *electionSeeds, 1.0/3); failed >= 0 {
		t.Errorf("seed %d: %s", failed, results[failed].failure)
	}
}

// A node confirms a leader that it didn't vote for, and restarts. It must still know that this leader existed.
func TestElectionRemembersConfirmedLeader(t *testing.T) {
	var saved ballot
	config := electionConfig{
		Self: 2, Nodes: 3, GreetEvery: electionGreetEvery, Lease: electionLease, Patience: electionPatience,
		Save: func(b ballot) error { saved = b; return nil }, Random: func() float64 { return 0 },
	}
	now := time.Now()
	e := newElection(config, saved, now)
	e.receive(message{Kind: "greet", Epoch: 5, From: 0, To: 2, Sent: now}, now)

	e = newElection(config, saved, now)
	out := e.receive(message{Kind: "greet", Epoch: 4, From: 1, To: 2, Sent: now}, now)
	if len(out) != 1 || out[0].Kind != "vote" || out[0].Yes || out[0].Epoch != 5 {
		t.Errorf("an older leader's greeting got %+v, want a refusal that names epoch 5", out)
	}
	now = now.Add(electionPatience)
	out = e.receive(message{Kind: "ask", Epoch: 6, From: 1, To: 2, Sent: now}, now)
	if len(out) != 1 || !out[0].Yes || out[0].Previous != 5 {
		t.Errorf("a request for a vote got %+v, want a yes that names epoch 5", out)
	}
}

// ANCHOR: drift

func TestElectionClockLimit(t *testing.T) {
	// Node 0 leads. Then the network between it and the others fails, and their clocks run faster than its own.
	twoLeaders := func(speed float64) bool {
		start := time.Now()
		clock := func(node, ms int) time.Time {
			if node > 0 {
				ms = int(float64(ms) * speed)
			}
			return start.Add(time.Duration(ms) * time.Millisecond)
		}
		var nodes []*election
		for i := range 3 {
			nodes = append(nodes, newElection(electionConfig{
				Self: i, Nodes: 3, Candidate: i < 2,
				GreetEvery: electionGreetEvery, Lease: electionLease, Patience: electionPatience,
				Save: func(ballot) error { return nil }, Random: func() float64 { return 0 },
			}, ballot{}, clock(i, -5000)))
		}
		for ms := range 5000 {
			var mail []message
			for i, n := range nodes {
				if ms == 0 || i > 0 {
					mail = append(mail, n.tick(clock(i, ms))...)
				}
			}
			for len(mail) > 0 { // messages take no time at all
				m := mail[0]
				mail = mail[1:]
				if ms == 0 || m.From > 0 && m.To > 0 {
					mail = append(mail, nodes[m.To].receive(m, clock(m.To, ms))...)
				}
			}
			_, _, old := nodes[0].leading(clock(0, ms))
			_, _, new := nodes[1].leading(clock(1, ms))
			if ms == 0 && !old {
				t.Fatal("node 0 should lead at first")
			}
			if old && new {
				return true
			}
		}
		return false
	}
	if twoLeaders(2) {
		t.Error("two leaders, though no clock runs more than twice as fast as another")
	}
	if !twoLeaders(2.01) {
		t.Error("no two leaders. Then the limit isn't where we think it is")
	}
}

// ANCHOR_END: drift

// A node that was cut off comes back. Whoever leads then must not even stumble.
func TestElectionReturningNodes(t *testing.T) {
	renewed := 0
	for seed := range 100 {
		s := newElectionSim(uint64(seed), 3+2*(seed%2), electionDrift)
		s.run(electionBound, nil)
		leader, epoch := s.leader, s.newest
		steady := func() {
			if s.leader != leader {
				s.fail("node %d led, and now it's %d", leader, s.leader)
			}
		}
		// The other holder goes, and with 5 nodes also one more. That one will vote for it.
		away := []int{s.holders[0] + s.holders[1] - leader}
		if len(s.nodes) == 5 {
			away = append(away, (s.holders[1]+1)%5)
		}
		leaderGoes := seed%4 >= 2
		if leaderGoes {
			away[0], leader = leader, away[0]
		}
		for _, i := range away {
			for j := range s.nodes {
				s.cut[i][j] = !slices.Contains(away, j)
				s.cut[j][i] = s.cut[i][j]
			}
		}
		if leaderGoes {
			s.run(electionBound, nil) // the other one takes over
			epoch = s.newest
		}
		s.run(10*time.Second, steady)
		s.cut = [5][5]bool{}
		s.run(10*time.Second, steady)
		if s.newest != epoch {
			renewed++
			if len(s.nodes) == 3 {
				s.fail("epoch %d became %d", epoch, s.newest)
			}
		}
		if node, e, _ := s.nodes[away[0]].e.leader(); node != leader || e != s.newest {
			s.fail("the returned node follows node %d in epoch %d, and not %d in %d", node, e, leader, s.newest)
		}
		if s.failure != "" {
			t.Fatalf("seed %d: %s", seed, s.failure)
		}
	}
	t.Logf("in %d of 100 stories, the leader moved to a newer epoch, without a pause", renewed)
}
