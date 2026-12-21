package main

import "time"

// ANCHOR: state

type electionConfig struct {
	Shard, Self, Nodes int
	Candidate          bool          // only the two nodes that hold the shard's data can lead it, but all nodes vote
	GreetEvery         time.Duration // how often a leader greets
	Lease              time.Duration // how long a confirmed greeting lets it lead
	Patience           time.Duration // how long whoever confirmed it won't vote for anybody else
	Save               func(ballot) error
	Random             func() float64 // from 0 to 1
}

const nobody = -1

// election decides who leads one shard, as seen by one node. It has no clock, no network and no goroutines: the caller
// says what time it is, delivers the messages, and sends those that come back. It isn't safe for concurrent use.
//
// The caller's clock must never be set or jump back while the node runs. A time.Time that went over the network
// has lost Go's protection against that.
type election struct {
	electionConfig
	ballot ballot // as saved: we take no part in older epochs any more
	newest uint64 // the highest epoch that we've heard of

	// As a voter.
	promisedTo  int
	promisedAt  time.Time
	seen        uint64 // the newest leader that we've confirmed, or been
	leaderNode  int
	leaderEpoch uint64

	// As a candidate.
	standAt time.Time // when we'll ask for votes, unless we hear from a leader
	asked   uint64    // the epoch that we want to lead
	askedAt time.Time // zero if we aren't waiting for votes
	votes   map[int]uint64

	// As a leader.
	leads     bool
	epoch     uint64
	previous  uint64
	confirmed []time.Time // for each node, when we sent the newest greeting that it confirmed
	greetAt   time.Time
}

// ANCHOR_END: state

func newElection(c electionConfig, saved ballot, now time.Time) *election {
	return &election{
		electionConfig: c,
		ballot:         saved,
		newest:         saved.Epoch,
		// We've forgotten whom we made a promise to, so we keep it towards everybody.
		promisedTo: nobody,
		promisedAt: now,
		// We've also forgotten whether that vote made a leader. Assuming it did can cost us some cached data.
		// Assuming it didn't could bring back old data.
		seen:       saved.Epoch,
		leaderNode: nobody,
		standAt:    now.Add(c.Patience + c.extra()),
		votes:      map[int]uint64{},
	}
}

// extra keeps two candidates from asking at the same moment again and again.
func (c electionConfig) extra() time.Duration {
	return time.Duration(c.Random() * float64(c.Lease/2))
}

func (e *election) majority() int { return e.Nodes/2 + 1 } // of all nodes, whether they answer or not

// ANCHOR: leading

// leading says whether this node leads right now. If so, previous is the newest leader before it, and data that is
// older than that must be thrown away.
//
// How do we know previous? A leader stays one only while a majority confirms its greetings. The next one needs the
// votes of a majority too, and any two majorities share a node. So one of the voters has confirmed the leader
// before, and says so in its vote. It can't have done it after voting, because a vote ends all older epochs.
// Not counted is a leader that got its votes and then not one majority for a greeting. It led for less than a
// lease, and its last changes are lost like those of any leader that crashes.
func (e *election) leading(now time.Time) (epoch, previous uint64, ok bool) {
	if !e.leads {
		return 0, 0, false
	}
	n := 1 // ourselves
	for _, sent := range e.confirmed {
		if now.Sub(sent) < e.Lease {
			n++
		}
	}
	return e.epoch, e.previous, n >= e.majority()
}

// ANCHOR_END: leading

// leader is who to pass a command on to. It's only a guess, which can be out of date.
func (e *election) leader() (node int, epoch uint64, known bool) {
	return e.leaderNode, e.leaderEpoch, e.leaderNode != nobody
}

// ANCHOR: tick

// tick must be called often, several times per GreetEvery. It returns the messages to send.
func (e *election) tick(now time.Time) []message {
	var out []message
	// A leader stands again if some node has seen a higher epoch and refuses its greetings because of that. It goes on
	// leading meanwhile, and the others have promised themselves to it anyway. So nobody notices.
	if e.Candidate && !now.Before(e.standAt) && (!e.leads || e.newest > e.epoch) {
		e.standAt = now.Add(e.Lease + e.extra())
		e.asked, e.askedAt, e.votes = e.newest+1, now, map[int]uint64{}
		out = append(e.toAll("ask", e.asked, now), e.count(now)...)
	}
	if e.leads && !now.Before(e.greetAt) {
		e.greetAt = now.Add(e.GreetEvery)
		out = append(out, e.toAll("greet", e.epoch, now)...)
	}
	return out
}

// ANCHOR_END: tick

func (e *election) toAll(kind string, epoch uint64, now time.Time) []message {
	var out []message
	for n := range e.Nodes {
		if n != e.Self {
			out = append(out, message{Kind: kind, Shard: e.Shard, Epoch: epoch, From: e.Self, To: n, Sent: now})
		}
	}
	return out
}

// ANCHOR: receive

// receive handles a message from another node and returns the messages to send. Any message can be old or a repetition.
func (e *election) receive(m message, now time.Time) []message {
	if m.From < 0 || m.From >= e.Nodes || m.From == e.Self {
		return nil // another node has a different list of nodes
	}
	answer := message{Shard: e.Shard, Epoch: m.Epoch, From: e.Self, To: m.From, Sent: m.Sent}
	refusal := answer
	refusal.Kind, refusal.Epoch = "vote", e.ballot.Epoch // so the other one learns about a newer epoch

	switch m.Kind {
	case "greet":
		if m.Epoch < e.ballot.Epoch {
			return []message{refusal}
		}
		if !e.support(m.From, m.Epoch, now) {
			return nil
		}
		e.seen, e.leaderNode, e.leaderEpoch = m.Epoch, m.From, m.Epoch
		answer.Kind = "confirm"
		return []message{answer}

	case "confirm":
		if e.leads && m.Epoch == e.epoch && m.Sent.After(e.confirmed[m.From]) {
			e.confirmed[m.From] = m.Sent // and not now: the other node's promise may have begun long ago
		}

	case "ask":
		if !e.vote(m.From, m.Epoch, now) {
			return []message{refusal}
		}
		answer.Kind, answer.Yes, answer.Previous = "vote", true, e.seen
		return []message{answer}

	case "vote":
		if !m.Yes {
			e.newest = max(e.newest, m.Epoch)
		} else if m.Epoch == e.asked && m.Sent.Equal(e.askedAt) {
			e.votes[m.From] = m.Previous
			return e.count(now)
		}
	}
	return nil
}

// ANCHOR_END: receive

// ANCHOR: vote

// vote says whether node gets our vote, and if so, saves it and makes the promise.
func (e *election) vote(node int, epoch uint64, now time.Time) bool {
	if epoch < e.ballot.Epoch || epoch == e.ballot.Epoch && node != e.ballot.Voted {
		return false
	}
	if node != e.promisedTo && now.Sub(e.promisedAt) < e.Patience {
		return false
	}
	if node != e.Self {
		_, _, leading := e.leading(now)
		// If two candidates wait for votes at the same time, the one with the lower number goes first. If each kept its
		// vote for itself, they could go on asking in turns for ever.
		if leading || node > e.Self && now.Sub(e.askedAt) < e.Lease {
			return false
		}
	}
	return e.support(node, epoch, now)
}

// support puts us behind node in this epoch, as its voter or because it already leads. Both must be saved: if a
// restart made us forget a leader that we confirmed, we could confirm an older one, or not mention it in our next vote.
func (e *election) support(node int, epoch uint64, now time.Time) bool {
	if epoch > e.ballot.Epoch {
		b := ballot{Epoch: epoch, Voted: node}
		if e.Save(b) != nil {
			return false
		}
		e.ballot = b
		e.newest = max(e.newest, epoch)
	}
	if node != e.leaderNode {
		e.leaderNode = nobody
	}
	e.promisedTo, e.promisedAt = node, now
	e.standAt = now.Add(e.Patience + e.extra())
	e.askedAt = time.Time{}
	e.leads = false
	return true
}

// ANCHOR_END: vote

// ANCHOR: count

// count makes us the leader if we have enough votes.
//
// We vote for ourselves last, when that completes the majority. A node that is cut off never gets that far. So its epoch
// doesn't run ahead, and when it comes back, it can simply confirm the leader that the others still have.
func (e *election) count(now time.Time) []message {
	askedAt := e.askedAt
	if len(e.votes)+1 < e.majority() || now.Sub(askedAt) >= e.Lease || !e.vote(e.Self, e.asked, now) {
		return nil
	}
	e.leads, e.epoch, e.previous = true, e.asked, e.seen
	e.confirmed = make([]time.Time, e.Nodes)
	for n, previous := range e.votes {
		e.previous = max(e.previous, previous)
		e.confirmed[n] = askedAt // a vote is a promise like any other, so we can lead at once
	}
	e.previous = min(e.previous, e.epoch-1) // a voter that restarted since our last try takes that for a leader
	e.seen, e.leaderNode, e.leaderEpoch = e.epoch, e.Self, e.epoch
	e.standAt, e.greetAt = now, now
	return e.tick(now)
}

// ANCHOR_END: count
