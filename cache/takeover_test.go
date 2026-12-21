package main

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestTakeover(t *testing.T) {
	t.Parallel()
	c := newCluster(t, 3, nil)
	c.ready()
	key := c.home(0)
	for i := range 200 {
		c.want(time.Second, "OK", 0, "SET", fmt.Sprint(key, i), "x")
	}
	c.want(time.Second, "OK", 0, "SET", key, "still here")
	time.Sleep(100 * time.Millisecond) // the copy needs a moment
	old := c.leaderOf(key)
	c.kill(old)
	took := c.want(8*time.Second, "still here", (old+1)%3, "GET", key)
	t.Logf("a new leader after %v", took)

	// The old one comes back empty, as the copy. Then the new one goes, and the data must be there again.
	c.start(old)
	c.ready()
	now := c.leaderOf(key)
	c.kill(now)
	c.want(8*time.Second, "still here", old, "GET", key)
}

// ANCHOR: cut_off

// The leader is alive, but alone. It must stop before the others choose a new one, and what it does alone must not survive.
func TestLeaderThatIsCutOff(t *testing.T) {
	t.Parallel()
	c := newCluster(t, 3, nil)
	c.ready()
	key := c.home(0)
	old := c.leaderOf(key)
	other := key + "-"
	for newRing(3, pointsPerShard).shard(other) != 0 {
		other += "-"
	}
	c.want(time.Second, "OK", old, "SET", key, "before")
	time.Sleep(100 * time.Millisecond)

	c.isolate(old, true)
	c.want(time.Second, "OK", old, "SET", key, "written alone") // it doesn't know yet
	c.want(time.Second, "OK", old, "SET", other, "written alone")
	time.Sleep(leaseTime)
	if got, err := c.ask(old, "GET", key); err != nil || !strings.HasPrefix(show(got), "(error) NOLEADER") {
		t.Errorf("cut off for longer than its lease, it still answers: %s %v", show(got), err)
	}
	c.want(8*time.Second, "before", (old+1)%3, "GET", key)
	c.want(time.Second, "OK", (old+1)%3, "SET", key, "after")

	c.isolate(old, false)
	c.want(8*time.Second, "after", old, "GET", key)

	// Now the old one is the copy. If the new leader dies, it leads again, and must have forgotten what it did alone.
	c.ready()
	c.kill(c.leaderOf(key))
	c.want(8*time.Second, "after", old, "GET", key)
	c.want(time.Second, "(nothing)", old, "GET", other)
}

// ANCHOR_END: cut_off

func TestWhoMayChangeACopy(t *testing.T) {
	t.Parallel()
	now := time.Now()
	e := newElection(electionConfig{Shard: 0, Self: 1, Nodes: 3, Candidate: true, GreetEvery: greetEvery, Lease: leaseTime, Patience: patience,
		Random: func() float64 { return 0 }, Save: func(ballot) error { return nil }}, ballot{}, now)
	e.receive(message{Kind: "greet", Epoch: 5, From: 0, To: 1, Sent: now}, now)
	s := &shard{store: newStore(1<<20, time.Now), election: e, feed: newFeed(1 << 20)}
	old, leader, again := &source{epoch: 4}, &source{epoch: 5}, &source{epoch: 5}
	news := dataFrame{Changes: []change{{Key: "k", Value: []byte("v")}}, Complete: true}
	if s.follow(old, now) || s.receive(old, news, now) {
		t.Error("a leader that was replaced changed the copy")
	}
	if !s.follow(leader, now) || !s.receive(leader, news, now) || s.dataEpoch != 5 {
		t.Error("the leader couldn't change the copy")
	}
	if !s.follow(again, now) || s.receive(leader, news, now) {
		t.Error("after a new connection, the old one must be dead")
	}
	if _, there := s.store.get("k"); there || s.dataEpoch != 0 {
		t.Error("a copy that starts again must start empty, and not count as complete")
	}
}

// The leader is frozen, or its cable is broken. Whoever asks another node must get an answer quickly, even if it's "no".
func TestAskingForAFrozenLeader(t *testing.T) {
	t.Parallel()
	c := newCluster(t, 3, nil)
	c.ready()
	key := c.home(0)
	old := c.leaderOf(key)
	other := (old + 1) % 3
	c.want(time.Second, "OK", other, "SET", key, "v")
	c.isolate(old, true)
	slow := 0
	for range 50 { // for half a second: the others still believe in the leader
		start := time.Now()
		if got, err := c.ask(other, "GET", key); err != nil || !strings.HasPrefix(show(got), "(error) NOLEADER") {
			t.Fatalf("%s %v", show(got), err)
		}
		if time.Since(start) > 5*time.Millisecond {
			slow++
		}
		time.Sleep(10 * time.Millisecond)
	}
	if slow > 10 {
		t.Errorf("%d of 50 had to wait", slow)
	}
}

// ANCHOR: frozen_in_the_middle

// The leader starts to work on a command, and stands still in the middle of it. When it goes on, it has been cut off for
// longer than its lease. It must not send the answer that it already has.
func TestLeaderFrozenInTheMiddle(t *testing.T) {
	t.Parallel()
	c := newCluster(t, 3, nil)
	c.ready()
	key := c.home(0)
	old := c.leaderOf(key)
	c.want(time.Second, "OK", old, "SET", key, "v")

	c.slow.Store(int64(1300 * time.Millisecond))
	answer := make(chan string)
	go func() {
		got, err := c.ask(old, "GET", key)
		answer <- fmt.Sprint(show(got), err)
	}()
	time.Sleep(50 * time.Millisecond)
	c.slow.Store(0)
	c.isolate(old, true)
	if got := <-answer; !strings.Contains(got, "NOLEADER") {
		t.Errorf("it answered %q", got)
	}
}

// ANCHOR_END: frozen_in_the_middle

func TestNoMajorityNoAnswers(t *testing.T) {
	t.Parallel()
	c := newCluster(t, 3, nil)
	c.ready()
	c.kill(1)
	c.kill(2)
	time.Sleep(leaseTime + 100*time.Millisecond)
	for shard := range 3 {
		if got, _ := c.ask(0, "SET", c.home(shard), "x"); !strings.HasPrefix(show(got), "(error) NOLEADER") {
			t.Errorf("shard %d: %s", shard, show(got))
		}
	}
	c.start(1)
	c.ready2(0, 1)
}

// ready2 waits until two nodes answer for every shard.
func (c *cluster) ready2(a, b int) {
	c.t.Helper()
	for shard := range 3 {
		c.want(10*time.Second, "OK", a, "SET", c.home(shard), "x")
		c.want(time.Second, "x", b, "GET", c.home(shard))
	}
}

// A copy can win an election although its data is bad: it was cut off for long, or never got everything.
func TestNewLeaderTrustsOnlyGoodData(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name      string
		dataEpoch uint64
		word      time.Duration // how long before the election the last word about the data came
		greet     time.Duration // the same for the last greeting
		keeps     bool
	}{
		{"up to date until the leader died", 7, 3 * time.Second, 3 * time.Second, true},
		{"from an older leader", 6, 3 * time.Second, 3 * time.Second, false},
		{"never complete", 0, 3 * time.Second, 3 * time.Second, false},
		{"greeted, but no data for a long time", 7, 5 * time.Second, 3 * time.Second, false},
		{"cut off from everything, long ago", 7, time.Hour, time.Hour, false},
	} {
		now := time.Now()
		start := now.Add(-2 * time.Hour)
		e := newElection(electionConfig{Shard: 0, Self: 1, Nodes: 3, Candidate: true, GreetEvery: greetEvery, Lease: leaseTime, Patience: patience,
			Random: func() float64 { return 0 }, Save: func(ballot) error { return nil }}, ballot{}, start)
		e.receive(message{Kind: "greet", Epoch: 7, From: 0, To: 1, Sent: start}, now.Add(-c.greet))
		for _, m := range e.tick(now) {
			if m.Kind == "ask" && m.To == 2 {
				e.receive(message{Kind: "vote", Epoch: m.Epoch, From: 2, To: 1, Sent: m.Sent, Yes: true, Previous: 7}, now)
			}
		}
		s := &shard{store: newStore(1<<20, time.Now), election: e, feed: newFeed(1 << 20), dataEpoch: c.dataEpoch,
			lastWord: now.Add(-c.word), lastGreet: now.Add(-c.greet)}
		s.store.set("k", []byte("v"), 0, "")
		if _, ok := s.lead(now); !ok {
			t.Fatalf("%s: it didn't win", c.name)
		}
		if _, there := s.store.get("k"); there != c.keeps {
			t.Errorf("%s: kept its data: %v, want %v", c.name, there, c.keeps)
		}
	}
}

func TestCopyThatIsTooSlow(t *testing.T) {
	t.Parallel()
	f, s := newFeed(100<<10), newStore(1<<20, time.Now)
	f.start(3, s)
	done, ok := f.begin(3)
	if !ok {
		t.Fatal("it leads")
	}
	<-done
	for i := range 1000 {
		s.set(fmt.Sprint("k", i), make([]byte, 500), 0, "")
	}
	if f.bytes > 100<<10 || len(f.changes) > 300 {
		t.Errorf("%d bytes in %d changes are waiting", f.bytes, len(f.changes))
	}
	if _, ok := f.take(3); ok {
		t.Error("the copy must start again")
	}
	done, _ = f.begin(3)
	<-done
	if changes, ok := f.take(3); ok || len(changes) > 0 {
		t.Error("everything there is doesn't fit under this limit")
	}
}

// ANCHOR: chaos

func TestChaos(t *testing.T) {
	type answer struct {
		at    time.Time
		node  int
		epoch uint64
	}
	var mu sync.Mutex
	history := make([][]answer, 3) // by shard
	c := newCluster(t, 3, func(node, shard int, epoch uint64) {
		mu.Lock()
		defer mu.Unlock()
		history[shard] = append(history[shard], answer{time.Now(), node, epoch})
	})
	c.ready()

	// Clients count, and ask any node. For each shard we remember when it last worked.
	var over atomic.Bool
	var worked [3]atomic.Int64
	var longest [3]atomic.Int64
	var done atomic.Int64
	var wg sync.WaitGroup
	keys := []string{c.home(0), c.home(1), c.home(2)}
	for i := range worked {
		worked[i].Store(time.Now().UnixNano())
	}
	for client := range 9 {
		wg.Go(func() {
			for !over.Load() {
				shard := client % 3
				got, err := c.ask(rand.IntN(3), "INCR", keys[shard])
				if _, ok := got.(int64); err == nil && ok {
					done.Add(1)
					now := time.Now().UnixNano()
					if gap := now - worked[shard].Swap(now); gap > longest[shard].Load() {
						longest[shard].Store(gap)
					}
				}
			}
		})
	}

	// One thing is broken at a time, so that a majority can always talk. Then there must always be a leader again.
	what := map[string]int{}
	for i := range 9 {
		victim := rand.IntN(3)
		switch kind := []string{"killed", "cut off", "two apart"}[i%3]; kind {
		case "killed":
			what[kind]++
			c.kill(victim)
			time.Sleep(3 * time.Second)
			c.start(victim)
		case "cut off":
			what[kind]++
			c.isolate(victim, true)
			time.Sleep(4 * time.Second)
			c.isolate(victim, false)
		case "two apart": // both can still talk to the third one
			what[kind]++
			c.cut(victim, (victim+1)%3, true)
			time.Sleep(3 * time.Second)
			c.cut(victim, (victim+1)%3, false)
		}
		c.ready()
	}
	over.Store(true)
	wg.Wait()

	takeovers := 0
	for shard, answers := range history {
		slices.SortFunc(answers, func(a, b answer) int { return a.at.Compare(b.at) })
		for i := 1; i < len(answers); i++ {
			before, now := answers[i-1], answers[i]
			if now.epoch < before.epoch || now.epoch == before.epoch && now.node != before.node {
				t.Fatalf("shard %d: node %d answered in epoch %d, and %v later node %d in epoch %d", shard,
					before.node, before.epoch, now.at.Sub(before.at), now.node, now.epoch)
			}
			if now.epoch > before.epoch {
				takeovers++
			}
		}
		if gap := time.Duration(longest[shard].Load()); gap > 5*time.Second {
			t.Errorf("shard %d had no leader for %v", shard, gap)
		}
	}
	if takeovers < 3 {
		t.Errorf("only %d takeovers: this test has proved nothing", takeovers)
	}
	t.Logf("%v; %d takeovers, %d counted, longest pauses %v %v %v", what, takeovers, done.Load(),
		time.Duration(longest[0].Load()), time.Duration(longest[1].Load()), time.Duration(longest[2].Load()))
}

// ANCHOR_END: chaos
