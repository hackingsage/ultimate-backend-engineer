package main

import "time"

// ANCHOR: change

// change is what happened to one key. A leader sends results to its copy, and not the commands that led to them:
// "take a token" depends on the time, and would come out differently over there.
type change struct {
	Key     string
	Deleted bool
	Value   []byte
	TTL     time.Duration // how long it still has, or 0 for ever. Not a time of day: two machines never agree on that.
}

// ANCHOR_END: change

// ANCHOR: message

// message is what nodes say to each other about who leads a shard.
type message struct {
	Kind     string // greet, confirm, ask or vote
	Shard    int
	Epoch    uint64
	From, To int
	Sent     time.Time // by the clock of whoever greeted or asked. The answer carries it back, and nobody else looks at it.
	Yes      bool      // in a vote
	Previous uint64    // in a vote: the newest leader's epoch that the voter has seen
}

// ballot is what a node must remember about a shard when it restarts, or it could vote twice.
type ballot struct {
	Epoch uint64 // the newest one that it has voted in
	Voted int    // for this node
}

// ANCHOR_END: message
