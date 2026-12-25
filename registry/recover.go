package main

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// A node that finds its folder empty may have confirmed entries and given votes that it has forgotten. So it's "recovering", and takes no
// part: it doesn't vote, and what it confirms doesn't count. But at the very first start, all folders are empty, and somebody has
// to begin.

// ANCHOR: recovery

type recovery struct {
	whoAt   time.Time       // when we'll ask the others again who they are
	others  map[int]message // their newest answers
	allSeen bool            // see mayStand
}

func (r *raft) startRecovery() {
	r.others = map[int]message{}
	if r.vote.State == unknown {
		// This is saved before anything else. After a restart, the folder isn't empty any more, and we'd look like a normal node.
		r.vote, r.voteChanged = vote{For: nobody, State: recovering}, true
	}
	r.countAgain(r.termAt(r.last())) // perhaps we were killed just before we could save that we count again
}

// knowsNothing: the others haven't told us yet how high the terms are.
func (r *raft) knowsNothing() bool { return r.vote.State == recovering && r.vote.Term == 0 }

// mayStand says whether we can be a leader.
//
// At the very first start, a new node waits until no other is recovering any more. Otherwise three of five could begin without the
// rest. Each of the other two would then see members and a node without its disk, and wait for ever. A member had no such wait to do: if
// there is one, everybody was new once.
func (r *raft) mayStand() bool {
	return r.vote.State == member || r.vote.State == fresh && r.allSeen
}

// askWho asks everybody who they are, again and again, until we know enough.
func (r *raft) askWho() {
	r.decide()
	if (r.knowsNothing() || r.vote.State == fresh && !r.allSeen) && !r.now.Before(r.whoAt) {
		r.whoAt = r.now.Add(r.Greet)
		r.sendAll(message{Kind: msgWho, Round: r.round})
	}
}

func (r *raft) heardWho(m message) {
	if m.Round == r.round { // otherwise it could be from before we lost our disk
		r.others[m.From] = m
		r.decide()
	}
}

// ANCHOR_END: recovery

// ANCHOR: decide

// are returns the nodes that said that they are in this state.
func (r *raft) are(state string) []int {
	var nodes []int
	for n, m := range r.others {
		if m.State == state {
			nodes = append(nodes, n)
		}
	}
	slices.Sort(nodes)
	return nodes
}

// decide finds out what we are, once everybody has answered.
func (r *raft) decide() {
	allAnswered := len(r.others) == r.Nodes-1
	members, alsoEmpty := len(r.are(member)), len(r.are(recovering))

	if r.knowsNothing() && allAnswered {
		switch {
		case members == 0:
			// Nobody has ever voted or saved an entry. If we had done so for somebody, that node would be a member.
			r.vote.State, r.voteChanged = fresh, true
		case alsoEmpty == 0:
			// We lost our disk. A vote that we've forgotten went to a node that has at least that vote's term. The same is true for
			// entries that we confirmed. So from the next term on, we've promised nothing to anybody. Today's leader steps down
			// when it hears of this term, and the next one is elected without us.
			var highest uint64
			for _, m := range r.others {
				highest = max(highest, m.Term)
			}
			r.newTerm(highest+1, nobody)
		}
	}
	if r.vote.State == fresh && (members > 0 || allAnswered && alsoEmpty == 0) {
		r.allSeen = true
	}
}

// ANCHOR_END: decide

// ANCHOR: count_again

// countAgain ends the recovery, once an entry of the current term is on our disk. term is that of the last entry there.
//
// The leader of this term was elected without us. So its voters had everything that was ever confirmed with our help, and it has
// that too, before its own first entry. What it *knows* to be confirmed may be less, so that isn't enough.
//
// This must only be called with entries that are saved already: the vote file is written before the log.
func (r *raft) countAgain(term uint64) {
	if r.vote.State == recovering && !r.knowsNothing() && term == r.vote.Term {
		r.vote.State, r.voteChanged = member, true
	}
}

// ANCHOR_END: count_again

func (r *raft) names(nodes []int) string {
	var names []string
	for _, n := range nodes {
		name := strconv.Itoa(n)
		if n < len(r.Names) {
			name = r.Names[n]
		}
		names = append(names, name)
	}
	return strings.Join(names, " and ")
}

// waiting says what this node needs before it takes part, for the log. It's empty if the node does take part.
func (r *raft) waiting() string {
	var missing []int
	for n := range r.Nodes {
		if _, answered := r.others[n]; n != r.Self && !answered {
			missing = append(missing, n)
		}
	}
	switch {
	case r.mayStand():
		return ""
	case r.vote.State == recovering && !r.knowsNothing():
		return "this node lost its disk. It gets everything from the next leader, and doesn't count until then"
	case r.knowsNothing() && len(r.are(member)) > 0 && len(r.are(recovering)) > 0:
		return fmt.Sprintf("this node lost its disk, and so did %s. If they don't come back with their data, stop all nodes, empty all folders and start again",
			r.names(r.are(recovering)))
	case len(missing) > 0:
		return fmt.Sprintf("this node's folder is empty or new. It needs an answer from every other node, and has none from %s", r.names(missing))
	default:
		return "this is the first start. Not all nodes are ready yet"
	}
}
