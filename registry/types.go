package main

// What the parts hand to each other. raft.go decides, disk.go saves, list.go remembers, and node.go connects them.

// ANCHOR: log_types

// ANCHOR: entry
// entry is one change in the log. Data is nil in the empty entry with which each leader begins its term.
type entry struct {
	Index uint64 `json:"index"` // 1, 2, 3, ...
	Term  uint64 `json:"term"`  // of the leader that put it there
	Data  []byte `json:"data,omitempty"`
}

// ANCHOR_END: entry

// vote is what a node must never forget, or it could vote twice.
type vote struct {
	Term  uint64 `json:"term"`
	For   int    `json:"for"`   // the node that got our vote in this term, or nobody
	State string `json:"state"` // see below
}

const nobody = -1

// The states of a node, as saved.
const (
	unknown    = ""           // the folder was empty
	recovering = "recovering" // it takes no part until it knows that it has everything it may have confirmed
	fresh      = "new"        // it may take part, but has never voted and never saved an entry
	member     = "member"
)

// snapshot is everything up to and including Index, so that the log before it can go.
type snapshot struct {
	Index uint64 `json:"index"` // 0: there's none
	Term  uint64 `json:"term"`
	Data  []byte `json:"data,omitempty"`
}

// ANCHOR_END: log_types

// ANCHOR: work

// work is what the core wants done. Vote, Snapshot and Entries must be saved, in this order, before After may be sent.
type work struct {
	Vote      *vote      // nil: unchanged
	Snapshot  *snapshot  // from the leader. It replaces the list and the whole log
	Entries   []entry    // they replace the log from Entries[0].Index on
	Now       []message  // may be sent at once, because they promise nothing
	After     []message  // only once the rest is saved
	Confirmed []entry    // to be applied, in this order
	Reads     []readDone // confirmed reads that are decided
}

// readDone says how a confirmed read ended. If OK, it may be answered as soon as the list has reached Index.
type readDone struct {
	ID    uint64
	Index uint64
	OK    bool
}

// ANCHOR_END: work

// change is what an entry's Data holds, as JSON.
type change struct {
	Kind    string `json:"kind"` // register, off, unsure, back, removed or cluster
	Service string `json:"service,omitempty"`
	ID      string `json:"id,omitempty"` // of the copy, or of the cluster
	URL     string `json:"url,omitempty"`
}

// copyOf is one running copy of a service.
type copyOf struct {
	ID    string `json:"id"`
	URL   string `json:"url"`
	State string `json:"state"` // ok or unsure
}

const (
	stateOK     = "ok"
	stateUnsure = "unsure"
)
