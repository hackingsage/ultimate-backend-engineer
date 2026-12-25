package main

import (
	"fmt"
	"slices"
	"time"
)

// ANCHOR: message

// message is what the nodes say to each other, as JSON. Every one can be lost, doubled, late, or overtaken by a later one.
type message struct {
	Kind  string `json:"kind"`
	From  int    `json:"from"`
	To    int    `json:"to"`
	Term  uint64 `json:"term"`            // the sender's
	State string `json:"state"`           // the sender's
	Round uint64 `json:"round,omitempty"` // an answer repeats the question's, so that nobody takes an old answer for a new one

	// A place in the log. With an append, it's the entry before the first one sent. With a question for votes, the asker's
	// last one. In an answer to an append, it's how far the logs are equal if Yes, and otherwise where to try next.
	Index   uint64 `json:"index,omitempty"`
	LogTerm uint64 `json:"log_term,omitempty"`

	Entries   []entry   `json:"entries,omitempty"`
	Confirmed uint64    `json:"confirmed,omitempty"` // how far the leader knows the log to be confirmed
	Snapshot  *snapshot `json:"snapshot,omitempty"`
	Yes       bool      `json:"yes,omitempty"`
}

const (
	msgWould    = "would"    // would you vote for me in the next term?
	msgIWould   = "i-would"  // the answer. It promises nothing
	msgAsk      = "ask"      // vote for me in this term
	msgVote     = "vote"     // the answer
	msgAppend   = "append"   // the leader's entries, or none: then it's just a greeting
	msgSnapshot = "snapshot" // the leader's list, for a node that is too far behind
	msgGot      = "got"      // the answer to both
	msgWho      = "who"      // see recover.go
	msgIAm      = "i-am"
)

// ANCHOR_END: message

type raftConfig struct {
	Self, Nodes              int
	Names                    []string      // only for messages to people
	Greet                    time.Duration // how often a leader greets
	PatienceMin, PatienceMax time.Duration // how long a node waits for a leader before it wants to be one
	Random                   func() float64
}

// ANCHOR: state

type role int

const (
	follower  role = iota
	asking         // whether the others would vote for us
	candidate      // for the current term
	leading
)

// raft decides what's in the log, as seen by one node. It has no clock, no network, no disk and no goroutines: the caller
// says what time it is, delivers messages, and does what work() returns. It isn't safe for concurrent use.
//
// Wrong clocks can only make it slow, never wrong.
type raft struct {
	raftConfig
	now  time.Time
	vote vote
	snap snapshot // the log before this is gone
	log  []entry  // what comes after snap

	confirmed uint64 // up to here, the log can't change any more
	handedOut uint64 // up to here, the caller got the confirmed entries

	role        role
	leaderNode  int
	leaderHeard time.Time    // when a leader last greeted us
	standAt     time.Time    // when we'll want to lead, unless we hear from a leader
	round       uint64       // the number of our newest question
	votes       map[int]bool // while asking, or a candidate

	// As a leader.
	ownFirst uint64      // the empty entry with which our term began
	next     []uint64    // for each node, the entry to send next
	match    []uint64    // for each node, how far its disk is known to be equal to our log
	heard    []time.Time // when each node last answered
	rounds   []uint64    // the newest round that each node answered
	greetAt  time.Time
	greetNow bool // there's news, so don't wait for greetAt
	unsent   bool // the current round hasn't been sent yet, so another read can join it
	reads    []openRead
	readID   uint64

	recovery

	// What work() returns next.
	voteChanged bool
	newSnapshot bool
	saveFrom    uint64 // the log from here on isn't saved yet, nor being saved
	sendNow     []message
	sendAfter   []message
	readsDone   []readDone
}

type openRead struct{ id, index, round uint64 }

// ANCHOR_END: state

// newRaft starts a node with what it had saved. All of it is empty at the very first start, and when the disk was lost.
func newRaft(c raftConfig, v vote, s snapshot, log []entry, now time.Time) *raft {
	// A power cut between saving a leader's snapshot and dropping our old log leaves both. If the old log had held the
	// snapshot's last entry, whatever followed would have at least its term.
	if len(log) > 0 && log[0].Term < s.Term {
		log = nil
	}
	r := &raft{
		raftConfig: c, now: now, vote: v, snap: s, log: slices.Clip(log),
		confirmed: s.Index, handedOut: s.Index, leaderNode: nobody,
		// Rounds begin anywhere, because answers to an earlier life of this node may still be on their way.
		round: uint64(c.Random() * (1 << 53)),
	}
	r.saveFrom = r.last() + 1
	r.waitAgain()
	r.startRecovery()
	return r
}

// waitAgain gives others the time to lead. It's random, so that two nodes seldom want to lead at the same moment, and not again and again.
//
// Hearing of a higher term is no reason to wait again. Otherwise a node with an old log, which can't win, could keep those from trying who can.
func (r *raft) waitAgain() {
	r.standAt = r.now.Add(r.PatienceMin + time.Duration(r.Random()*float64(r.PatienceMax-r.PatienceMin)))
}

func (r *raft) majority() int { return r.Nodes/2 + 1 } // of all nodes, whether they answer or not

func (r *raft) last() uint64 { return r.snap.Index + uint64(len(r.log)) }

// termAt is the term of an entry that isn't older than our snapshot.
func (r *raft) termAt(index uint64) uint64 {
	if index == r.snap.Index {
		return r.snap.Term
	}
	return r.log[index-r.snap.Index-1].Term
}

// from returns the log from an entry on.
func (r *raft) from(index uint64) []entry { return r.log[index-r.snap.Index-1:] }

// ANCHOR: tick

// tick must be called often, several times per Greet.
func (r *raft) tick(now time.Time) {
	r.now = now
	switch {
	case !r.mayStand():
		r.askWho()
	case r.role == leading && !r.inTouchWithMajority():
		r.follow(nobody) // the others may have a new leader by now, and we would never hear of it
	case r.role == leading && !now.Before(r.greetAt):
		r.greet()
	case r.role != leading && !now.Before(r.standAt):
		r.askFirst()
	}
}

// ANCHOR_END: tick

// ANCHOR: step_down

func (r *raft) inTouchWithMajority() bool {
	n := 1 // ourselves
	for _, at := range r.heard {
		if r.now.Sub(at) < r.PatienceMax {
			n++
		}
	}
	return n >= r.majority()
}

// ANCHOR_END: step_down

// leader is who to pass a change on to. It's only a guess. inTouch is false if we haven't heard from any leader for a while.
func (r *raft) leader() (node int, term uint64, inTouch bool) {
	return r.leaderNode, r.vote.Term, r.role == leading || r.now.Sub(r.leaderHeard) < r.PatienceMax
}

// send puts a message on its way. Only a leader's messages may leave before everything is saved: they promise nothing, and its
// term was saved before anybody voted for it. All others wait.
func (r *raft) send(to int, m message) {
	m.From, m.To, m.Term, m.State = r.Self, to, r.vote.Term, r.vote.State
	if m.Kind == msgAppend || m.Kind == msgSnapshot {
		r.sendNow = append(r.sendNow, m)
	} else {
		r.sendAfter = append(r.sendAfter, m)
	}
}

func (r *raft) sendAll(m message) {
	for n := range r.Nodes {
		if n != r.Self {
			r.send(n, m)
		}
	}
}

// ANCHOR: receive

// receive handles a message from another node.
func (r *raft) receive(m message, now time.Time) {
	r.now = now
	if m.From < 0 || m.From >= r.Nodes || m.From == r.Self || m.To != r.Self {
		return // another node has a different list of nodes
	}
	switch {
	case m.Kind == msgWho:
		r.send(m.From, message{Kind: msgIAm, Round: m.Round})
		return
	case m.Kind == msgIAm:
		r.heardWho(m)
		return
	case r.knowsNothing():
		return
	case m.Term > r.vote.Term:
		r.newTerm(m.Term, nobody)
	}

	switch m.Kind {
	case msgWould:
		r.send(m.From, message{Kind: msgIWould, Round: m.Round, Yes: r.wouldVote(m)})
	case msgAsk:
		r.send(m.From, message{Kind: msgVote, Round: m.Round, Yes: r.giveVote(m)})
	case msgIWould, msgVote:
		waiting := r.role == asking && m.Kind == msgIWould || r.role == candidate && m.Kind == msgVote
		if waiting && m.Yes && m.Round == r.round {
			r.votes[m.From] = true
			r.count()
		}
	case msgAppend, msgSnapshot:
		// If it's from an old leader, the answer tells it so. It mustn't repeat the round then: the same node may lead in our term
		// by now, after a restart, and would take that for an answer to one of its new rounds.
		answer := message{Kind: msgGot}
		if m.Term == r.vote.Term {
			answer.Round = m.Round
			r.follow(m.From)
			r.leaderHeard = now
			r.waitAgain()
			answer.Index, answer.Yes = r.take(m)
		}
		r.send(m.From, answer)
	case msgGot:
		if r.role == leading && m.Term == r.vote.Term {
			r.heardFrom(m)
		}
	}
}

// ANCHOR_END: receive

// ANCHOR: vote

// newTerm moves on to a higher term. A leader of an older one is none any more.
func (r *raft) newTerm(term uint64, voteFor int) {
	r.vote.Term, r.vote.For = term, voteFor
	if r.vote.State == fresh {
		r.vote.State = member // every vote and every entry has a term, so this comes before both
	}
	r.voteChanged = true
	r.follow(nobody)
}

// follow makes us a follower, of nobody if we don't know who leads.
func (r *raft) follow(leader int) {
	for _, read := range r.reads {
		r.readsDone = append(r.readsDone, readDone{ID: read.id})
	}
	r.reads = nil
	if r.role == leading {
		r.waitAgain()
	}
	r.role, r.leaderNode = follower, leader
}

// ANCHOR: ask_first

// askFirst asks whether we would win, before we raise our term. A node that was cut off would otherwise come back with a high
// term, and a healthy leader would have to go because of it.
func (r *raft) askFirst() {
	r.follow(nobody)
	r.role = asking
	r.waitAgain()
	r.votes = map[int]bool{r.Self: true}
	r.round++
	r.sendAll(message{Kind: msgWould, Round: r.round, Index: r.last(), LogTerm: r.termAt(r.last())})
	r.count()
}

func (r *raft) wouldVote(m message) bool {
	hasLeader := r.role == leading || r.now.Sub(r.leaderHeard) < r.PatienceMin
	return r.vote.State != recovering && m.Term == r.vote.Term && !hasLeader && r.asNewAsOurs(m)
}

// ANCHOR_END: ask_first

// ANCHOR: stand

// stand asks for real votes. We vote for ourselves too, but that only counts once it's saved.
func (r *raft) stand() {
	r.newTerm(r.vote.Term+1, r.Self)
	r.role = candidate
	r.waitAgain()
	r.votes = map[int]bool{}
	r.round++
	r.sendAll(message{Kind: msgAsk, Round: r.round, Index: r.last(), LogTerm: r.termAt(r.last())})
}

// ANCHOR_END: stand

// ANCHOR: give_vote

// giveVote says whether the asker gets our vote. There's only one per term, or there could be two leaders.
func (r *raft) giveVote(m message) bool {
	free := r.vote.For == nobody || r.vote.For == m.From
	if r.vote.State == recovering || m.Term != r.vote.Term || !free || !r.asNewAsOurs(m) {
		return false
	}
	r.vote.For, r.voteChanged = m.From, true
	r.follow(nobody)
	r.waitAgain()
	return true
}

// asNewAsOurs compares the ends of two logs. Whoever has all confirmed entries never votes for somebody who doesn't. A majority has
// them, and a leader needs the votes of a majority. So every leader has them.
func (r *raft) asNewAsOurs(m message) bool {
	ours := r.termAt(r.last())
	return m.LogTerm > ours || m.LogTerm == ours && m.Index >= r.last()
}

// ANCHOR_END: give_vote

func (r *raft) count() {
	if len(r.votes) < r.majority() {
		return
	}
	if r.role == asking {
		r.stand()
	} else {
		r.lead()
	}
}

// ANCHOR_END: vote

// ANCHOR: lead

func (r *raft) lead() {
	r.role, r.leaderNode = leading, r.Self
	r.next, r.match = make([]uint64, r.Nodes), make([]uint64, r.Nodes)
	r.heard, r.rounds = make([]time.Time, r.Nodes), make([]uint64, r.Nodes)
	for n := range r.Nodes {
		r.next[n] = r.last() + 1 // a guess. The answers will correct it
		if n != r.Self {
			r.heard[n] = r.now
		}
	}
	r.match[r.Self] = r.last() // our vote was saved, and so was everything before it
	r.ownFirst = r.last() + 1
	r.appendOwn(nil)
}

func (r *raft) appendOwn(data []byte) {
	r.log = append(r.log, entry{Index: r.last() + 1, Term: r.vote.Term, Data: data})
	r.greetNow = true
}

// propose adds changes to the log. They have happened once work() returns them as Confirmed, with this term. ok is false if we don't
// lead.
func (r *raft) propose(data [][]byte, now time.Time) (first, term uint64, ok bool) {
	r.tick(now) // we may have been frozen, and shouldn't lead any more
	if r.role != leading {
		return 0, 0, false
	}
	first = r.last() + 1
	for _, d := range data {
		r.appendOwn(d)
	}
	return first, r.vote.Term, true
}

// ANCHOR_END: lead

// ANCHOR: send_log

// shortcut: about 1 MB of entries per message. Send more, or compress them, if followers can't keep up.
// The tests make it smaller, so that a log arrives in many pieces.
var maxAppend = 1 << 20

// greet sends each node what it lacks, or just a greeting.
func (r *raft) greet() {
	r.greetAt, r.greetNow, r.unsent = r.now.Add(r.Greet), false, false
	for n := range r.Nodes {
		if n != r.Self {
			r.sendLog(n)
		}
	}
}

func (r *raft) sendLog(to int) {
	next := r.next[to]
	// ANCHOR: send_snapshot
	if next <= r.snap.Index { // we don't have that entry any more
		s := r.snap
		r.send(to, message{Kind: msgSnapshot, Round: r.round, Snapshot: &s})
		r.next[to] = s.Index + 1
		return
	}
	// ANCHOR_END: send_snapshot
	entries, size := r.from(next), 0
	for i, e := range entries {
		if size += len(e.Data) + 64; size > maxAppend && i > 0 {
			entries = entries[:i]
			break
		}
	}
	r.send(to, message{
		Kind: msgAppend, Round: r.round, Index: next - 1, LogTerm: r.termAt(next - 1), Entries: entries, Confirmed: r.confirmed,
	})
	r.next[to] += uint64(len(entries)) // we don't wait for the answer. If this gets lost, the next one is refused
}

// ANCHOR_END: send_log

// ANCHOR: take

// ANCHOR: take_entries
// take puts a leader's entries into our log. It returns how far the logs are now equal, or, if they don't fit together, where the
// leader should try next.
func (r *raft) take(m message) (index uint64, ok bool) {
	if m.Kind == msgSnapshot {
		return r.takeSnapshot(m.Snapshot)
	}
	if !r.has(m.Index, m.LogTerm) {
		if r.last() < m.Index {
			return r.last(), false
		}
		return r.confirmed, false // up to there, all logs are equal
	}
	for i, e := range m.Entries {
		// Only an entry that differs removes what follows. This message can be older than one that brought us more, and we've told
		// the leader that we have it.
		if !r.has(e.Index, e.Term) {
			r.replace(m.Entries[i:])
			break
		}
	}
	end := m.Index + uint64(len(m.Entries))
	r.confirmed = max(r.confirmed, min(m.Confirmed, end)) // after end, our log may differ
	return end, true
}

// has says whether our log has this entry. If it does, everything before it is equal too: each entry was only taken because the
// one before it was right.
func (r *raft) has(index, term uint64) bool {
	return index < r.snap.Index || index <= r.last() && r.termAt(index) == term
}

func (r *raft) replace(entries []entry) {
	first := entries[0].Index
	if first <= r.confirmed {
		panic(fmt.Sprintf("raft: node %d should replace entry %d, but it's confirmed up to %d. Did a majority lose its disks?",
			r.Self, first, r.confirmed))
	}
	// Clip makes append copy the log. The old one may just be on its way to the disk or to other nodes.
	r.log = append(slices.Clip(r.log[:first-r.snap.Index-1]), entries...)
	r.saveFrom = min(r.saveFrom, first)
}

// ANCHOR_END: take_entries

// ANCHOR: take_snapshot

func (r *raft) takeSnapshot(s *snapshot) (index uint64, ok bool) {
	if s == nil {
		return r.confirmed, false
	}
	if s.Index > r.confirmed && !r.has(s.Index, s.Term) {
		r.snap, r.log, r.newSnapshot = *s, nil, true
		r.saveFrom, r.handedOut = s.Index+1, s.Index
	}
	r.confirmed = max(r.confirmed, s.Index) // only confirmed entries get into a snapshot
	return s.Index, true
}

// ANCHOR_END: take_snapshot

// ANCHOR_END: take

// ANCHOR: confirm

// heardFrom handles an answer to an append or a snapshot, in our own term.
func (r *raft) heardFrom(m message) {
	n := m.From
	counts := m.State != recovering
	if counts {
		r.heard[n] = r.now
		r.rounds[n] = max(r.rounds[n], m.Round)
	}
	// Does this answer the newest entries that we sent? Only then is it time for more. If every answer brought new entries, and some messages
	// arrive twice, there would be more and more of them.
	more := m.Index+1 >= r.next[n]
	if !m.Yes {
		more = m.Index >= r.match[n]
		r.next[n] = max(r.match[n], min(r.next[n]-1, m.Index)) + 1
	} else {
		r.next[n] = max(r.next[n], m.Index+1)
		if counts {
			r.match[n] = max(r.match[n], m.Index)
		}
	}
	if more && r.next[n] <= r.last() {
		r.sendLog(n)
	}
	r.confirm()
}

// confirm finds the newest entry that a majority has on its disks.
//
// It must be from our own term. An older one can be on a majority's disks and still be replaced, by a leader that has a newer
// entry and got its votes from the others. Once one of ours is confirmed, no such leader is possible, and all before it are safe too.
func (r *raft) confirm() {
	sorted := slices.Sorted(slices.Values(r.match))
	index := sorted[r.Nodes-r.majority()]
	if index > r.confirmed && r.termAt(index) == r.vote.Term {
		r.confirmed = index
		r.greetNow = true // the others wait for this news
	}
	r.finishReads()
}

// ANCHOR_END: confirm

// ANCHOR: read

// read begins a confirmed read. work() will say how it ended. ok is false if we don't lead.
//
// Another leader may have taken over without our knowing. So we greet once more: if a majority still answers in our term after the read
// began, then nobody else could have confirmed anything before that.
func (r *raft) read(now time.Time) (id uint64, ok bool) {
	r.tick(now)
	if r.role != leading {
		return 0, false
	}
	if !r.unsent {
		r.round++
		r.unsent, r.greetNow = true, true
	}
	r.readID++
	// A new leader has all confirmed entries, but doesn't know yet which ones they are, until its own first one is confirmed.
	r.reads = append(r.reads, openRead{id: r.readID, index: max(r.confirmed, r.ownFirst), round: r.round})
	r.finishReads()
	return r.readID, true
}

func (r *raft) finishReads() {
	for len(r.reads) > 0 {
		read := r.reads[0]
		n := 1 // ourselves
		for _, round := range r.rounds {
			if round >= read.round {
				n++
			}
		}
		if n < r.majority() || r.confirmed < read.index {
			return // and those after it have to wait too
		}
		r.readsDone = append(r.readsDone, readDone{ID: read.id, Index: read.index, OK: true})
		r.reads = r.reads[1:]
	}
}

// ANCHOR_END: read

// ANCHOR: compact

// compact drops the log up to a snapshot that the caller made of its list, and has saved.
func (r *raft) compact(s snapshot) {
	if s.Index <= r.snap.Index {
		return // meanwhile we got a newer one from the leader
	}
	r.log = slices.Clone(r.from(s.Index + 1))
	r.snap = s
}

// ANCHOR_END: compact

// ANCHOR: work

// work returns what has come up since the last call. It may be called again before that is saved, as long as the caller saves one after
// the other and calls saved() in the same order.
func (r *raft) work() work {
	if r.greetNow && r.role == leading {
		r.greet()
	}
	w := work{Now: r.sendNow, After: r.sendAfter, Reads: r.readsDone}
	r.sendNow, r.sendAfter, r.readsDone = nil, nil, nil
	if r.voteChanged {
		v := r.vote
		w.Vote, r.voteChanged = &v, false
	}
	if r.newSnapshot {
		s := r.snap
		w.Snapshot, r.newSnapshot = &s, false
	}
	if r.saveFrom <= r.last() {
		w.Entries = r.from(r.saveFrom)
		r.saveFrom = r.last() + 1
	}
	if r.handedOut < r.confirmed {
		w.Confirmed = r.from(r.handedOut + 1)[:r.confirmed-r.handedOut]
		r.handedOut = r.confirmed
	}
	return w
}

// saved says that all of w is on the disk. Only now do our own vote and our own copy of an entry count.
func (r *raft) saved(w work) {
	if v := w.Vote; v != nil && r.role == candidate && v.Term == r.vote.Term && v.For == r.Self {
		r.votes[r.Self] = true
		r.count()
	}
	var term uint64 // of the last entry that was saved
	if w.Snapshot != nil {
		term = w.Snapshot.Term
	}
	if n := len(w.Entries); n > 0 {
		term = w.Entries[n-1].Term
		if r.role == leading && term == r.vote.Term {
			r.match[r.Self] = w.Entries[n-1].Index
			r.confirm()
		}
	}
	r.countAgain(term)
}

// ANCHOR_END: work
