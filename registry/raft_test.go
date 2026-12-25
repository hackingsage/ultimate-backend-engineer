package main

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// table is a small cluster for stories that are told step by step. Messages and disks take no time here, and nothing happens by chance.
type table struct {
	t     *testing.T
	now   time.Time
	seats []*seat
	pass  func(m *message) bool // may change a message, or lose it. nil: all arrive as they are
	truth []entry               // everything that was applied anywhere

	yesToAll bool // whoever asks first is told yes at once, even if it's cut off
}

type seat struct {
	r     *raft // nil: the node is down
	luck  float64
	lives int
	vote  vote
	snap  snapshot
	log   []entry
	reads []readDone
}

// newTable makes nodes with empty folders that don't run yet. The one with the lowest number is the first to lose its patience.
func newTable(t *testing.T, nodes int) *table {
	b := &table{t: t, now: time.Now()}
	for i := range nodes {
		b.seats = append(b.seats, &seat{luck: 0.2 * float64(i)})
	}
	return b
}

func (b *table) start(nodes ...int) {
	for _, i := range nodes {
		n := b.seats[i]
		n.lives++
		random := func() float64 { return n.luck + 1e-6*float64(n.lives) }
		c := raftConfig{Self: i, Nodes: len(b.seats), Greet: raftGreet, PatienceMin: raftPatienceMin, PatienceMax: raftPatienceMax, Random: random}
		n.r = newRaft(c, n.vote, n.snap, slices.Clone(n.log), b.now)
		b.settle()
	}
}

func (b *table) stop(nodes ...int) {
	for _, i := range nodes {
		b.seats[i].r = nil
	}
}

// wipe stops a node and empties its folder.
func (b *table) wipe(i int) {
	b.seats[i] = &seat{luck: b.seats[i].luck, lives: b.seats[i].lives}
}

// settle does all work and delivers all messages, until nothing is left to do.
func (b *table) settle() {
	b.t.Helper()
	for again := true; again; {
		again = false
		for i, n := range b.seats {
			if n.r == nil {
				continue
			}
			w := n.r.work()
			if reflect.DeepEqual(w, work{}) {
				continue
			}
			again = true
			b.save(n, w)
			n.r.saved(w)
			for _, e := range w.Confirmed {
				if e.Index == uint64(len(b.truth))+1 {
					b.truth = append(b.truth, e)
				} else if was := b.truth[e.Index-1]; !reflect.DeepEqual(was, e) {
					b.t.Fatalf("node %d applied %+v, but %+v was confirmed", i, e, was)
				}
			}
			n.reads = append(n.reads, w.Reads...)
			for _, m := range append(w.Now, w.After...) {
				b.deliver(m)
			}
		}
	}
}

func (b *table) save(n *seat, w work) {
	if w.Vote != nil {
		n.vote = *w.Vote
	}
	if w.Snapshot != nil {
		n.snap, n.log = *w.Snapshot, nil
	}
	if w.Entries != nil {
		n.log = slices.DeleteFunc(n.log, func(e entry) bool { return e.Index >= w.Entries[0].Index })
		n.log = append(n.log, w.Entries...)
	}
}

func (b *table) deliver(m message) {
	if b.yesToAll && m.Kind == msgWould {
		m.Kind, m.From, m.To, m.Yes = msgIWould, m.To, m.From, true
	} else if b.pass != nil && !b.pass(&m) {
		return
	}
	if n := b.seats[m.To]; n.r != nil {
		n.r.receive(m, b.now)
	}
}

func (b *table) run(d time.Duration) {
	b.t.Helper()
	for end := b.now.Add(d); b.now.Before(end); {
		b.now = b.now.Add(20 * time.Millisecond)
		for _, n := range b.seats {
			if n.r != nil {
				n.r.tick(b.now)
				b.settle()
			}
		}
	}
}

func (b *table) until(what string, ready func() bool) {
	b.t.Helper()
	for end := b.now.Add(20 * time.Second); !ready(); b.run(20 * time.Millisecond) {
		if b.now.After(end) {
			for i, n := range b.seats {
				if n.r != nil {
					b.t.Logf("%d: role %d, %+v, last %d, confirmed %d, %s", i, n.r.role, n.r.vote, n.r.last(), n.r.confirmed, n.r.waiting())
				}
			}
			b.t.Fatalf("it never happened: %s", what)
		}
	}
}

// leader returns the node that leads in the newest term, or nobody.
func (b *table) leader() int {
	leader, term := nobody, uint64(0)
	for i, n := range b.seats {
		if n.r != nil && n.r.role == leading && n.r.vote.Term > term {
			leader, term = i, n.r.vote.Term
		}
	}
	return leader
}

// all says whether every running node counts, follows the same leader, and has everything.
func (b *table) all() bool {
	leader := b.leader()
	for _, n := range b.seats {
		if n.r != nil && (leader == nobody || n.vote.State != member || n.r.leaderNode != leader || n.r.confirmed != b.seats[leader].r.last()) {
			return false
		}
	}
	return leader != nobody
}

func (b *table) propose(i int, data string) (index uint64) {
	b.t.Helper()
	first, _, ok := b.seats[i].r.propose([][]byte{[]byte(data)}, b.now)
	if !ok {
		b.t.Fatalf("node %d doesn't lead", i)
	}
	b.settle()
	return first
}

// want checks a fact in the middle of a story.
func (b *table) want(ok bool, what string, args ...any) {
	b.t.Helper()
	if !ok {
		b.t.Fatalf("this should be so, and isn't: "+what, args...)
	}
}

// cutLog keeps the entries after index on their way to a node.
func cutLog(m *message, to int, index uint64) {
	if m.Kind == msgAppend && m.To == to {
		m.Entries = slices.DeleteFunc(slices.Clone(m.Entries), func(e entry) bool { return e.Index > index })
	}
}

// ANCHOR: old_term

// This is figure 8 of the Raft paper. An entry of an older term is on a majority's disks, and is replaced all the same.
func TestOldTermEntry(t *testing.T) {
	first := entry{Index: 1, Term: 1}
	old := entry{Index: 2, Term: 2, Data: []byte("old")}
	other := entry{Index: 2, Term: 3, Data: []byte("other")}
	for _, ownArrives := range []bool{false, true} {
		b := newTable(t, 5)
		for i, second := range []*entry{&old, &old, nil, nil, &other} {
			b.seats[i].luck = []float64{0, 0.7, 0.8, 0.9, 0.3}[i] // so node 0 leads first, and then node 4 if it can
			b.seats[i].vote = vote{Term: 3, For: nobody, State: member}
			b.seats[i].log = []entry{first}
			if second != nil {
				b.seats[i].log = append(b.seats[i].log, *second)
			}
		}

		b.seats[4].vote.Term = 4 // it still hears that node 0 stands

		// Node 0 leads in term 4 and copies the old entry to nodes 2 and 3. Now four of five have it. Node 0's own entry gets stuck.
		b.pass = func(m *message) bool {
			if !ownArrives {
				cutLog(m, m.To, 2)
			}
			return true
		}
		b.start(0, 1, 2, 3)
		b.until("node 0 leads", func() bool { return b.leader() == 0 })
		b.until("the old entry is on four disks", func() bool { return len(b.seats[2].log) >= 2 && len(b.seats[3].log) >= 2 })
		b.run(time.Second)

		// Node 0 dies, and node 4 comes. Its last entry is newer than the old one.
		b.stop(0)
		b.pass = nil
		b.start(4)
		if !ownArrives {
			b.want(len(b.truth) == 0, "nothing is confirmed by counting the copies of an old entry")
			b.until("node 4 leads", func() bool { return b.leader() == 4 })
			b.until("everybody has everything", b.all)
			b.want(string(b.truth[1].Data) == "other", "the old entry is gone")
			continue
		}
		b.want(len(b.truth) == 3, "with an entry of its own term, node 0 could confirm all three")
		b.until("everybody has everything", b.all) // the table checks that nothing confirmed was replaced
		b.want(string(b.seats[4].r.from(2)[0].Data) == "old", "node 4 had to give up its entry")
	}
}

// ANCHOR_END: old_term

func TestReturningNodeDoesNotDisturb(t *testing.T) {
	for _, askFirst := range []bool{true, false} {
		b := newTable(t, 3)
		b.yesToAll = !askFirst
		b.start(0, 1, 2)
		b.until("everybody is there", b.all)
		leader, term := b.leader(), b.seats[0].r.vote.Term
		gone := (leader + 1) % 3
		b.pass = func(m *message) bool { return m.From != gone && m.To != gone }
		b.run(10 * time.Second)
		b.pass = nil
		b.until("everybody is there again", b.all)
		after := b.seats[b.leader()].r.vote.Term
		if askFirst {
			b.want(b.leader() == leader && after == term, "node %d still leads in term %d. Now it's node %d in term %d", leader, term, b.leader(), after)
		} else {
			b.want(after > term, "without asking first, the healthy leader has to go")
		}
		t.Logf("asking first %v: term %d before, and %d after", askFirst, term, after)
	}
}

// The most impatient node lacks an entry, so it can't win. If each higher term made the others wait again, they would never get to try.
func TestShortLogDoesNotBlockTheOthers(t *testing.T) {
	b := newTable(t, 3)
	b.seats[0].luck, b.seats[1].luck, b.seats[2].luck = 0.4, 0.5, 0
	b.pass = func(m *message) bool { return m.Kind != msgAsk || m.From == 0 }
	b.start(0, 1, 2)
	b.until("everybody is there", b.all)
	b.pass = func(m *message) bool { return m.From != 2 && m.To != 2 }
	b.propose(0, "x")
	b.want(b.seats[1].r.confirmed+1 >= b.seats[0].r.confirmed && b.seats[2].r.last() < b.seats[1].r.last(), "node 2 lacks an entry")
	b.stop(0)
	b.pass, b.yesToAll = nil, true // so that it raises the term every time
	b.until("node 1 leads", func() bool { return b.leader() == 1 })
}

// ANCHOR: frozen

// A leader is frozen, clock and all, as a virtual machine can be. Meanwhile the others elect a new one and confirm a change. Then somebody
// asks the old one.
func TestFrozenLeaderRead(t *testing.T) {
	b := newTable(t, 3)
	b.start(0, 1, 2)
	b.until("everybody is there", b.all)
	b.want(b.leader() == 0, "node 0 leads")

	frozen, then := b.seats[0].r, b.now
	b.stop(0)
	b.until("there's a new leader", func() bool { return b.leader() > 0 })
	b.propose(b.leader(), "news")

	b.seats[0].r = frozen
	id, ok := frozen.read(then) // it thinks that no time has passed
	b.want(ok, "it still believes that it leads")
	b.settle()
	b.want(slices.Equal(b.seats[0].reads, []readDone{{ID: id}}), "the read failed, and wasn't answered from the old list. Got %+v", b.seats[0].reads)

	// If its clock went on, it doesn't even try.
	b.until("everybody is there again", b.all)
	leader := b.leader()
	asleep := b.seats[leader].r
	b.stop(leader)
	b.run(5 * time.Second)
	_, ok = asleep.read(b.now)
	b.want(!ok, "a leader that slept for 5 s steps down before it does anything")
}

// ANCHOR_END: frozen

// A new leader has a confirmed change, but doesn't know yet that it's confirmed.
func TestNewLeaderRead(t *testing.T) {
	b := newTable(t, 3)
	b.start(0, 1, 2)
	b.until("everybody is there", b.all)
	b.pass = func(m *message) bool { m.Confirmed = min(m.Confirmed, 1); return true }
	index := b.propose(0, "x")
	b.want(b.seats[0].r.confirmed == index && b.seats[1].r.confirmed < index, "only the leader knows that it's confirmed")
	b.stop(0)
	b.pass = func(m *message) bool { cutLog(m, 2, index); return true } // node 1's own entry gets stuck
	b.until("node 1 leads", func() bool { return b.leader() == 1 })
	id, ok := b.seats[1].r.read(b.now)
	b.settle()
	b.run(time.Second)
	b.want(ok && len(b.seats[1].reads) == 0, "the read waits")
	b.pass = nil
	b.until("the read is answered", func() bool { return len(b.seats[1].reads) > 0 })
	done := b.seats[1].reads[0]
	b.want(done.ID == id && done.OK && done.Index >= index, "it sees the change. Got %+v", done)
}

// A leader restarts and leads again in a new term. Then a greeting from its first life arrives late. The answer has the new term, but it says nothing
// about the new rounds, though the old ones may have had higher numbers. The simulation found this one, in seed 8762 of its day.
func TestAnswerToEarlierLifeIsNoRound(t *testing.T) {
	b := newTable(t, 3)
	b.start(0, 1, 2)
	b.until("everybody is there", b.all)
	b.stop(0)
	b.until("there's another leader", func() bool { return b.leader() > 0 })
	b.start(0)
	b.until("everybody is there again", b.all)

	leader := b.leader()
	r := b.seats[leader].r
	b.deliver(message{Kind: msgAppend, From: leader, To: 0, Term: r.vote.Term - 1, Round: 1 << 60})
	b.settle()
	b.pass = func(*message) bool { return false }
	_, ok := r.read(b.now)
	b.settle()
	b.want(ok && len(b.seats[leader].reads) == 0, "nobody has answered the round of this read")
}

// ANCHOR: wiped

// The helper of a confirmed change loses its disk. The node that's elected next has the change, but doesn't know that it's confirmed.
func TestWipedMustWaitForLeadersOwnEntry(t *testing.T) {
	const W, A, B = 0, 1, 2
	b := newTable(t, 3)
	b.start(W, A, B)
	b.until("everybody is there", b.all)
	for b.seats[W].r.last() < 9 {
		b.propose(W, "x")
	}
	b.until("everybody has 9 entries, and knows it", func() bool { return b.all() && b.seats[A].r.confirmed == 9 && b.seats[B].r.confirmed == 9 })

	// Entry 10 gets to A only. W confirms it, and nobody hears of that.
	b.pass = func(m *message) bool { m.Confirmed = min(m.Confirmed, 9); return m.To != B && m.From != B }
	b.propose(W, "ten")
	b.want(b.seats[W].r.confirmed == 10, "W has confirmed entry 10")
	b.want(b.seats[A].r.last() == 10 && b.seats[A].r.confirmed == 9 && b.seats[B].r.last() == 9, "A has it but doesn't know, B doesn't have it")

	// W comes back empty, and A leads. Entries 10 and 11, A's own first one, don't get through to anybody.
	b.wipe(W)
	b.pass = func(m *message) bool { cutLog(m, m.To, 9); return true }
	b.start(W)
	b.until("A leads", func() bool { return b.leader() == A })
	b.run(time.Second)
	w := b.seats[W]
	b.want(w.r.last() == 9 && w.r.confirmed == b.seats[A].r.confirmed, "W has everything that A knows to be confirmed")
	b.want(w.vote.State == recovering, "that isn't enough to count")

	// If it counted, B could now win with its vote, and entry 10 would be gone.
	b.stop(A)
	b.run(10 * time.Second)
	b.want(b.leader() == nobody, "B doesn't win")

	b.pass = nil
	b.start(A)
	b.until("everybody has everything", b.all)
	b.want(w.vote.State == member && string(w.r.from(10)[0].Data) == "ten", "W counts again, and has entry 10")
}

// ANCHOR_END: wiped

func TestWipedRestartsWhileRecovering(t *testing.T) {
	b := newTable(t, 3)
	b.start(0, 1, 2)
	b.until("everybody is there", b.all)
	last := b.propose(0, "x")
	b.wipe(2)

	// Killed before it has any answer.
	b.pass = func(m *message) bool { return m.Kind != msgIAm }
	b.start(2)
	b.run(time.Second)
	b.want(b.seats[2].vote == vote{For: nobody, State: recovering}, "the first thing it saves is that it's recovering")
	b.stop(2)

	// Killed again and again when it has a part of the log.
	b.pass = func(m *message) bool { cutLog(m, 2, last); return true }
	for range 3 {
		b.start(2)
		b.run(5 * time.Second)
		n := b.seats[2]
		b.want(n.vote.State == recovering && n.vote.Term > 0 && n.r.last() == last, "it's still recovering. Got %+v", n.vote)
		b.stop(2)
	}
	b.start(2)
	leader := b.leader()
	b.stop(leader)
	b.run(10 * time.Second)
	b.want(b.leader() == nobody, "it still doesn't vote")
	b.start(leader)
	b.until("the others have a leader", func() bool { return b.leader() != nobody })
	b.run(time.Second)

	// Killed after its new entries are saved, and before it could save that it counts again. Nothing new may come after that.
	b.stop(2)
	n, leads := b.seats[2], b.seats[b.leader()]
	b.want(n.vote.State == recovering, "it's recovering until now")
	n.vote.Term, n.log = leads.vote.Term, slices.Clone(leads.log)
	b.pass = nil
	b.start(2)
	b.until("it counts again", b.all)
}

// ANCHOR: wiped_first

// The power fails everywhere, and W's disk doesn't survive it. W and B come back first. They would be a majority.
func TestWipedAfterPowerCut(t *testing.T) {
	const W, A, B = 0, 1, 2
	b := newTable(t, 3)
	b.start(W, A, B)
	b.until("everybody is there", b.all)
	b.pass = func(m *message) bool { return m.To != B && m.From != B }
	index := b.propose(W, "only on W and A")
	b.want(uint64(len(b.truth)) == index, "it's confirmed")
	b.stop(W, A, B)
	b.wipe(W)
	b.pass = nil

	b.start(W)
	b.run(5 * time.Second)
	b.start(B)
	b.run(20 * time.Second)
	b.want(b.leader() == nobody, "nobody leads without A")
	b.want(strings.HasSuffix(b.seats[W].r.waiting(), "none from 1"), "W says whom it waits for. Got %q", b.seats[W].r.waiting())

	b.start(A)
	b.until("everybody has everything", b.all)
	b.want(string(b.seats[B].r.from(index)[0].Data) == "only on W and A", "the change is still there")
}

// ANCHOR_END: wiped_first

func TestTwoWiped(t *testing.T) {
	b := newTable(t, 5)
	b.start(0, 1, 2, 3, 4)
	b.until("everybody is there", b.all)
	b.wipe(3)
	b.wipe(4)
	b.start(3, 4)
	for range 30 { // the other three go on
		b.propose(b.leader(), "x")
		b.run(time.Second)
	}
	for _, i := range []int{3, 4} {
		b.want(b.seats[i].vote == vote{For: nobody, State: recovering}, "node %d takes no part. Got %+v", i, b.seats[i].vote)
		says := b.seats[i].r.waiting()
		b.want(strings.Contains(says, fmt.Sprintf("so did %d.", 7-i)) && strings.Contains(says, "empty all folders"), "it says what to do. Got %q", says)
	}

	// With one more gone, four of five run, but only two count.
	b.stop(2)
	b.run(10 * time.Second)
	b.want(b.leader() == nobody, "the cluster waits")
	b.start(2)
	b.until("it goes on", func() bool { return b.leader() != nobody })
	b.want(b.seats[b.leader()].vote.State == member, "the leader has a disk")

	// What a recovering node answers doesn't even keep a leader in office.
	leader := b.leader()
	r := b.seats[leader].r
	n := message{Kind: msgGot, From: 3, To: leader, Term: r.vote.Term, State: recovering, Yes: true, Index: r.last() + 0}
	b.stop(0, 1, 2)
	index, _, _ := r.propose([][]byte{[]byte("alone")}, b.now)
	w := r.work()
	r.saved(w)
	for _, from := range []int{3, 4} {
		n.From, n.Index = from, index
		r.receive(n, b.now)
	}
	b.want(r.confirmed < index, "two answers of recovering nodes confirm nothing")
	b.now = b.now.Add(raftPatienceMax)
	for _, from := range []int{3, 4} {
		n.From = from
		r.receive(n, b.now)
	}
	r.tick(b.now)
	b.want(r.role == follower, "the leader has stepped down")
}

// A healthy leader must go because of a recovering node, though everybody tells anyone who asks that they have a leader.
func TestWipedMakesLeaderStepDown(t *testing.T) {
	b := newTable(t, 3)
	b.start(0, 1, 2)
	b.until("everybody is there", b.all)
	b.run(time.Second)
	term := b.seats[0].r.vote.Term
	b.want(b.leader() == 0, "node 0 leads")
	b.wipe(2)

	votes := 0
	b.pass = func(m *message) bool {
		if m.From == 2 && m.Yes && (m.Kind == msgVote || m.Kind == msgIWould) {
			votes++
		}
		return true
	}
	would := message{Kind: msgWould, From: 2, To: 1, Term: term, Index: 99, LogTerm: term}
	b.want(!b.seats[1].r.wouldVote(would), "node 1 has a leader, and wants no other")
	b.start(2)
	b.until("node 2 goes one term further", func() bool { return b.seats[2].r.vote.Term == term+1 })
	b.want(b.seats[2].r.vote.State == recovering, "it's recovering")
	b.until("the leader hears of it", func() bool { return b.leader() == nobody })
	b.want(b.seats[0].r.vote.Term == term+1, "that's why it went")
	b.until("there's a new leader, and everybody counts", b.all)
	b.want(votes == 0, "it was elected without node 2")
	b.want(b.seats[2].r.vote.Term > term+1, "it's a newer term")
}

// Every order in which the nodes can come up, one by one, with long and with short breaks, and with answers that are lost.
func TestFirstStart(t *testing.T) {
	var orders func(rest, order []int, do func([]int))
	orders = func(rest, order []int, do func([]int)) {
		if len(rest) == 0 {
			do(order)
		}
		for i := range rest {
			orders(slices.Delete(slices.Clone(rest), i, i+1), append(slices.Clone(order), rest[i]), do)
		}
	}
	for _, nodes := range [][]int{{0}, {0, 1, 2}, {0, 1, 2, 3, 4}} {
		for _, pause := range []time.Duration{0, 150 * time.Millisecond, 5 * time.Second} {
			orders(nodes, nil, func(order []int) {
				b := newTable(t, len(nodes))
				for _, i := range order {
					b.want(b.leader() == nobody, "nobody leads before all have been there. Order %v", order)
					b.start(i)
					b.run(pause)
				}
				b.until(fmt.Sprintf("everybody is there, order %v", order), b.all)
			})
		}
	}
	// ANCHOR: first_start_five
	// Two of five hear nothing from each other for a while. If the other three began, each of the two would believe that two disks are gone.
	b := newTable(t, 5)
	b.pass = func(m *message) bool { return m.Kind != msgIAm || m.From+m.To != 3+4 }
	b.start(0, 1, 2, 3, 4)
	b.run(10 * time.Second)
	b.want(b.leader() == nobody, "the three wait for them")
	b.want(b.seats[0].r.waiting() != "", "and say so")
	b.pass = nil
	b.until("everybody is there", b.all)
	// ANCHOR_END: first_start_five

	// One of three loses its disk after another has just become new, and a third restarts and has forgotten that all were new.
	b = newTable(t, 3)
	b.start(0, 1, 2)
	b.pass = func(m *message) bool { return m.Kind != msgAsk || m.To == 0 } // node 0 is a member, the others are new
	b.until("node 0 votes for itself", func() bool { return b.seats[0].vote.Term > 0 })
	b.want(b.seats[1].vote.State == fresh, "node 1 is still new")
	b.wipe(2)
	b.stop(1)
	b.start(1, 2)
	b.pass = nil
	b.until("everybody is there again", b.all)
}

// An answer from before the disk was lost says how high the terms were then, and not what this node has done since.
func TestOldAnswerToWho(t *testing.T) {
	b := newTable(t, 3)
	b.start(0, 1, 2)
	b.until("everybody is there", b.all)
	b.wipe(2)
	b.pass = func(m *message) bool { return false }
	b.start(2)
	for from := range 2 {
		b.seats[2].r.receive(message{Kind: msgIAm, From: from, To: 2, State: fresh, Round: b.seats[2].r.round - 1}, b.now)
	}
	b.settle()
	b.want(b.seats[2].vote.State == recovering && b.seats[2].r.knowsNothing(), "it still waits for new answers")
}

// A follower that lacks a part of the log gets a snapshot, and an entry behind the snapshot that it already has stays: it has told a leader
// that it's saved.
func TestSnapshot(t *testing.T) {
	b := newTable(t, 3)
	b.start(0, 1, 2)
	b.until("everybody is there", b.all)
	b.stop(2)
	for range 20 {
		b.propose(0, "x")
	}
	last := b.seats[0].r.last()
	for _, i := range []int{0, 1} {
		n := b.seats[i]
		n.snap = snapshot{Index: last - 5, Term: n.r.termAt(last - 5), Data: []byte("list")}
		n.r.compact(n.snap)
		n.r.compact(snapshot{Index: 3, Term: 1}) // an older one is ignored
		b.want(n.r.last() == last && len(n.r.log) == 5, "the log after the snapshot stays")
	}
	b.start(2)
	b.until("node 2 has everything", b.all)
	b.want(string(b.seats[2].snap.Data) == "list" && len(b.seats[2].log) == 5, "it got a snapshot and the rest")

	n := b.seats[2]
	n.r.confirmed = last - 8 // it could just as well not know yet
	n.r.snap, n.r.log = snapshot{}, slices.Clone(b.truth)
	n.r.receive(message{Kind: msgSnapshot, From: 0, To: 2, Term: n.r.vote.Term, Snapshot: &b.seats[0].snap}, b.now)
	b.want(n.r.last() == last, "a snapshot removes nothing behind it that fits")
}

// The power fails after a leader's snapshot was saved, and before the old log was dropped.
func TestOldLogBehindSnapshot(t *testing.T) {
	c := raftConfig{Nodes: 3, Random: func() float64 { return 0 }}
	s := snapshot{Index: 5, Term: 4}
	r := newRaft(c, vote{Term: 4, State: member}, s, []entry{{Index: 6, Term: 3}, {Index: 7, Term: 3}}, time.Now())
	if r.last() != 5 {
		t.Errorf("entries of an older term than the snapshot's were kept: %+v", r.log)
	}
	r = newRaft(c, vote{Term: 4, State: member}, s, []entry{{Index: 6, Term: 4}}, time.Now())
	if r.last() != 6 {
		t.Error("an entry that fits was dropped")
	}
}

// An old greeting speaks only of what came before it. What follows in our log may be from another leader.
func TestGreetingConfirmsOnlyWhatItCovers(t *testing.T) {
	c := raftConfig{Self: 1, Nodes: 3, Random: func() float64 { return 0 }}
	log := []entry{{Index: 1, Term: 1}, {Index: 2, Term: 1}, {Index: 3, Term: 1}}
	r := newRaft(c, vote{Term: 2, State: member}, snapshot{}, log, time.Now())
	r.receive(message{Kind: msgAppend, From: 0, To: 1, Term: 2, Index: 1, LogTerm: 1, Confirmed: 3}, time.Now())
	w := r.work()
	if len(w.Confirmed) != 1 || w.After[0].Index != 1 || !w.After[0].Yes {
		t.Errorf("confirmed %d entries, and answered %+v", len(w.Confirmed), w.After)
	}
	// And it removes nothing.
	r.receive(message{Kind: msgAppend, From: 0, To: 1, Term: 2, Entries: log[:1]}, time.Now())
	if r.last() != 3 {
		t.Errorf("an old message cut the log to %d entries", r.last())
	}
}

// Alone, a node must wait for its own disk: before that, it has neither its vote nor its copy.
func TestNodeAloneWaitsForItsDisk(t *testing.T) {
	b := newTable(t, 1)
	b.start(0)
	b.run(20 * time.Millisecond) // nobody else has to be asked
	r := b.seats[0].r
	b.now = b.now.Add(raftPatienceMax)
	r.tick(b.now)
	elected := r.work()
	b.want(r.role == candidate, "its vote isn't saved yet")
	r.saved(elected)
	b.want(r.role == leading, "now it is")
	own := r.work()
	b.want(r.confirmed == 0 && len(own.Entries) == 1, "its entry isn't saved yet")
	r.saved(own)
	b.want(r.confirmed == 1, "now it is")
}

// Messages travel as JSON, and nothing may get lost on the way.
func TestMessageJSON(t *testing.T) {
	m := message{
		Kind: msgAppend, From: 1, To: 2, Term: 3, State: member, Round: 1<<63 + 1, Index: 5, LogTerm: 6, Confirmed: 7, Yes: true,
		Entries:  []entry{{Index: 1, Term: 2, Data: []byte(`{"a":1}`)}, {Index: 2, Term: 2}},
		Snapshot: &snapshot{Index: 8, Term: 9, Data: []byte("x")},
	}
	v := reflect.ValueOf(m)
	for i := range v.NumField() {
		if v.Field(i).IsZero() {
			t.Errorf("this test forgot %s", v.Type().Field(i).Name)
		}
	}
	data, err := json.Marshal(m)
	var got message
	if err != nil || json.Unmarshal(data, &got) != nil || !reflect.DeepEqual(got, m) {
		t.Errorf("sent %+v, got %+v", m, got)
	}
}

// TestOldLogGetsNoVote: the simulation needs thousands of stories to miss this rule, because asking first has the same one.
func TestOldLogGetsNoVote(t *testing.T) {
	now := time.Now()
	log := []entry{{Index: 1, Term: 1}, {Index: 2, Term: 2}}
	for _, c := range []struct {
		index, term uint64 // of the candidate's last entry
		want        bool
	}{{2, 2, true}, {1, 3, true}, {3, 2, true}, {1, 2, false}, {9, 1, false}, {0, 0, false}} {
		r := newRaft(raftConfig{Self: 0, Nodes: 3, Greet: time.Second, PatienceMin: time.Second, PatienceMax: 2 * time.Second, Random: func() float64 { return 0 }},
			vote{Term: 5, For: nobody, State: member}, snapshot{}, log, now)
		r.receive(message{Kind: msgAsk, From: 1, Term: 6, State: member, Index: c.index, LogTerm: c.term}, now)
		w := r.work()
		if len(w.After) != 1 || w.After[0].Yes != c.want {
			t.Errorf("our log ends with entry 2 of term 2, the candidate's with %d of term %d. We answered %+v", c.index, c.term, w.After)
		}
	}
}
