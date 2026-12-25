package main

import (
	"slices"
	"testing"
)

// Wrong on purpose: a cluster that copies changes without Raft. The book's chapter "Agreeing Is Hard" explains why
// each version loses a change that was confirmed. Don't fix it.

// ANCHOR: copying

// copying is three nodes. The leader adds each change to its list and sends it to the others.
type copying struct {
	lists  [3][]string
	leader int
	enough int // so many nodes must have a change before the caller hears "confirmed"
}

// change makes a change. Only the nodes in reached get it: the way to the others is broken.
func (c *copying) change(what string, reached ...int) (confirmed bool) {
	for _, n := range append(reached, c.leader) {
		c.lists[n] = append(c.lists[n], what)
	}
	return 1+len(reached) >= c.enough
}

// takeOver makes a node the new leader. The others copy its list.
func (c *copying) takeOver(leader int) {
	c.leader = leader
	for n := range c.lists {
		c.lists[n] = slices.Clone(c.lists[leader])
	}
}

// ANCHOR_END: copying

func (c *copying) lost(what string) bool { return !slices.Contains(c.lists[c.leader], what) }

// ANCHOR: copying_tests

func TestCopyingAtOnce(t *testing.T) {
	c := copying{enough: 1}
	confirmed := c.change("ledger is at 8083") // and node 0 dies before anybody else has it
	c.takeOver(1)
	if !confirmed || !c.lost("ledger is at 8083") {
		t.Error("this version should lose a confirmed change")
	}
}

func TestCopyingToMost(t *testing.T) {
	c := copying{enough: 2}
	confirmed := c.change("ledger is at 8083", 1) // node 1 has it too, and then node 0 dies
	c.takeOver(2)                                 // but node 2 is the first to notice
	if !confirmed || !c.lost("ledger is at 8083") {
		t.Error("this version should lose a confirmed change")
	}
}

// ANCHOR_END: copying_tests

// ANCHOR: longest

// takeOverLongest asks two nodes, and the one with the longer list leads.
func (c *copying) takeOverLongest(a, b int) {
	if len(c.lists[b]) > len(c.lists[a]) {
		a = b
	}
	c.takeOver(a)
}

func TestCopyingLongestList(t *testing.T) {
	c := copying{enough: 2}
	c.change("ledger is at 8083", 1)
	c.takeOverLongest(1, 2) // node 1 has it, so it leads
	if c.lost("ledger is at 8083") {
		t.Error("now the change should survive")
	}

	c = copying{enough: 2}
	c.change("x is at 9001") // node 0 is cut off. It reaches nobody, so nothing of this is confirmed
	c.change("y is at 9002")
	c.leader = 1 // meanwhile the others have a new leader
	confirmed := c.change("ledger is at 8083", 2)
	c.takeOverLongest(0, 2) // node 1 dies, and node 0 is back
	if !confirmed || !c.lost("ledger is at 8083") {
		t.Error("this version should lose a confirmed change")
	}
}

// ANCHOR_END: longest
