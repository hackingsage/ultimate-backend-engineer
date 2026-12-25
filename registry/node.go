package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	mathrand "math/rand/v2"
	"slices"
	"sync"
	"time"
)

const (
	tickEvery     = 50 * time.Millisecond
	changeLimit   = 5 * time.Second // then a change that isn't confirmed gets errMaybe
	stuckAfter    = 2 * time.Second
	mostAtOnce    = 500    // changes that go into one record, with one sync
	snapshotEvery = 10_000 // entries
)

var (
	// ANCHOR: no_leader
	errNoLeader = errors.New("there's no leader now, and nothing was changed. Try another node")
	errMaybe    = errors.New("the change may have been made, or not. It's safe to try again")
	// ANCHOR_END: no_leader
)

// ANCHOR: node

// node connects the parts. One goroutine, run, owns the core, the disk and the silence. Everybody else hands it a function
// and waits. The list can be read at any time, even while the disk is stuck.
type node struct {
	self  int
	peers *peers
	log   *slog.Logger

	raft    *raft
	disk    *disk
	silence silence
	term    uint64 // in which we lead, or 0
	ready   bool   // we lead, and have applied everything from before our term
	lookAt  time.Time
	said    string // the last thing that we've said about waiting

	appliedTerm uint64 // of the last entry in the list
	snapped     uint64 // the last entry in our newest snapshot

	proposed map[uint64]proposal // by index: waiting for their entry to be confirmed
	reads    map[uint64]chan error

	calls     chan func(now time.Time)
	proposals chan proposal

	mu      sync.RWMutex // protects what follows. Only run changes it
	list    *list
	applied uint64 // the last entry that's in the list
	touch   touch
	turned  time.Time     // when run last got this far. It's old if the disk is stuck
	news    chan struct{} // closed when anything here changes, and replaced by a new one
}

// touch is what a node knows about the cluster.
type touch struct {
	Leader  int // or nobody
	Term    uint64
	InTouch bool
	Waiting string // what it needs before it takes part, or ""
}

type proposal struct {
	change change
	term   uint64
	done   chan result // has room for one
}

type result struct {
	index uint64
	err   error
}

// ANCHOR_END: node

func newNode(self int, names []string, d *disk, v vote, s snapshot, log []entry, p *peers, logger *slog.Logger) (*node, error) {
	n := &node{self: self, peers: p, log: logger, disk: d, list: newList(), applied: s.Index, appliedTerm: s.Term, snapped: s.Index,
		proposed: map[uint64]proposal{}, reads: map[uint64]chan error{}, touch: touch{Leader: nobody}, news: make(chan struct{}),
		calls: make(chan func(time.Time), 256), proposals: make(chan proposal, mostAtOnce)}
	if s.Index > 0 {
		var err error
		if n.list, err = loadList(s.Data); err != nil {
			return nil, err
		}
	}
	n.raft = newRaft(raftConfig{Self: self, Nodes: len(names), Names: names, Greet: 200 * time.Millisecond, PatienceMin: time.Second, PatienceMax: 2 * time.Second,
		Random: mathrand.Float64}, v, s, log, time.Now())
	return n, nil
}

// ANCHOR: run

// run works until ctx ends, or until the disk fails. A node that can't save must not go on.
func (n *node) run(ctx context.Context) error {
	tick := time.NewTicker(tickEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case call := <-n.calls:
			call(time.Now())
			for range len(n.calls) { // all that wait by now, so that they share one trip to the disk and to the others
				(<-n.calls)(time.Now())
			}
		case p := <-n.proposals:
			n.propose(p)
		case <-tick.C:
		}
		now := time.Now()
		n.mu.Lock()
		n.turned = now
		n.mu.Unlock()
		n.raft.tick(now)
		if err := n.settle(); err != nil {
			return err
		}
		n.lead(now)
		if err := n.settle(); err != nil { // what lead has proposed
			return err
		}
	}
}

// ANCHOR: settle
// settle does what the core asks for, until it has no more wishes. The order matters: a message that relies on something saved
// goes out after the saving, and a caller hears "done" after the list has changed.
func (n *node) settle() error {
	for {
		w := n.raft.work()
		if w.Vote == nil && w.Snapshot == nil && len(w.Entries)+len(w.Now)+len(w.After)+len(w.Confirmed)+len(w.Reads) == 0 {
			n.look()
			return nil
		}
		n.peers.send(w.Now)
		if w.Vote != nil || w.Snapshot != nil || len(w.Entries) > 0 {
			if err := n.disk.save(w); err != nil {
				return fmt.Errorf("can't save, so this node stops: %w", err)
			}
		}
		n.raft.saved(w)
		n.peers.send(w.After)
		if err := n.apply(w); err != nil {
			return err
		}
		if err := n.compact(); err != nil {
			return err
		}
	}
}

// ANCHOR_END: settle

// ANCHOR_END: run

// ANCHOR: apply_work

// apply brings the list up to date, and answers those who waited for it.
func (n *node) apply(w work) error {
	if w.Snapshot == nil && len(w.Confirmed) == 0 && len(w.Reads) == 0 {
		return nil
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	defer n.wake()
	if w.Snapshot != nil {
		l, err := loadList(w.Snapshot.Data)
		if err != nil {
			return err
		}
		n.list, n.applied, n.appliedTerm, n.snapped = l, w.Snapshot.Index, w.Snapshot.Term, w.Snapshot.Index
		for index, p := range n.proposed { // the entry is somewhere in the snapshot, or was replaced by another one
			if index <= n.applied {
				n.answer(index, p, errMaybe)
			}
		}
	}
	for _, e := range w.Confirmed {
		var err error
		if e.Data != nil {
			var c change
			if err = json.Unmarshal(e.Data, &c); err != nil {
				return fmt.Errorf("entry %d: %w", e.Index, err)
			}
			err = n.list.apply(e.Index, c)
		}
		n.applied, n.appliedTerm = e.Index, e.Term
		n.ready = n.ready || n.term != 0 && e.Term == n.term
		if p, waits := n.proposed[e.Index]; waits {
			if p.term != e.Term {
				err = errNoLeader // another leader's entry took the place of ours
			}
			n.answer(e.Index, p, err)
		}
	}
	for _, r := range w.Reads { // the list has everything that was confirmed when the read began: it's at least at r.Index now
		done := n.reads[r.ID]
		delete(n.reads, r.ID)
		if !r.OK || n.applied < r.Index {
			done <- errNoLeader
		} else {
			done <- nil
		}
	}
	return nil
}

// ANCHOR_END: apply_work

// ANCHOR: compact

// compact saves the list and drops the log that led to it, once that has become long.
func (n *node) compact() error {
	if n.applied-n.snapped < snapshotEvery {
		return nil
	}
	s := snapshot{Index: n.applied, Term: n.appliedTerm, Data: n.list.dump()}
	if err := n.disk.compact(s, n.raft.from(n.applied+1)); err != nil {
		return err
	}
	n.raft.compact(s)
	n.snapped = s.Index
	return nil
}

// ANCHOR_END: compact

func (n *node) answer(index uint64, p proposal, err error) {
	delete(n.proposed, index)
	p.done <- result{index, err}
}

// wake lets everybody look again who waits for news. The caller holds mu.
func (n *node) wake() {
	close(n.news)
	n.news = make(chan struct{})
}

// look notices when we've become the leader, or aren't any more, and tells everybody how things stand.
func (n *node) look() {
	leader, term, inTouch := n.raft.leader()
	led := n.term
	if n.term = 0; leader == n.self {
		n.term = term
	}
	if n.term != led {
		n.ready = false
		n.silence.begin(time.Now())
		for index, p := range n.proposed {
			n.answer(index, p, errMaybe)
		}
		if n.term != 0 {
			n.log.Info("this node leads", "term", term)
		} else {
			n.log.Info("this node doesn't lead any more", "term", term)
		}
	}
	now := touch{Leader: leader, Term: term, InTouch: inTouch, Waiting: n.raft.waiting()}
	if now.Waiting != n.said {
		if n.said = now.Waiting; now.Waiting != "" {
			n.log.Warn("waiting", "for", now.Waiting)
		} else {
			n.log.Info("this node takes part")
		}
	}
	if now != n.touch {
		n.mu.Lock()
		n.touch = now
		n.wake()
		n.mu.Unlock()
	}
}

// ANCHOR: lead

// lead is what only the leader does: once a second, it looks who is silent.
func (n *node) lead(now time.Time) {
	if !n.ready || now.Before(n.lookAt) {
		return
	}
	n.lookAt = now.Add(time.Second)
	changes := n.silence.look(n.list, now)
	if n.list.Cluster == "" {
		changes = append(changes, change{Kind: "cluster", ID: rand.Text()})
	}
	var data [][]byte
	for _, c := range changes {
		if c.Kind != "back" {
			n.log.Info("proposing", "change", c.Kind, "service", c.Service, "copy", c.ID)
		}
		data = append(data, encode(c))
	}
	if len(data) > 0 {
		n.raft.propose(data, now)
	}
}

// ANCHOR_END: lead

func encode(c change) []byte {
	data, err := json.Marshal(c)
	if err != nil {
		panic(err) // strings always work
	}
	return data
}

// ANCHOR: propose

// propose puts a change into the log, and with it all others that wait by now. So many clients share one trip to the disk.
func (n *node) propose(first proposal) {
	waiting := []proposal{first}
	for range min(len(n.proposals), mostAtOnce-1) { // nobody else takes from it, so there are at least that many
		waiting = append(waiting, <-n.proposals)
	}
	var data [][]byte
	var taken []proposal
	for _, p := range waiting {
		// Only for a registration may the list answer at once. It doesn't know yet what still waits in the log: a copy that signs off
		// could be in there.
		if p.change.Kind == "register" && n.ready {
			if err := n.list.check(p.change); err != nil {
				p.done <- result{err: err}
				continue
			}
		}
		data, taken = append(data, encode(p.change)), append(taken, p)
	}
	if len(taken) == 0 {
		return
	}
	index, term, ok := uint64(0), uint64(0), false
	if n.ready {
		index, term, ok = n.raft.propose(data, time.Now())
	}
	for i, p := range taken {
		if !ok {
			p.done <- result{err: errNoLeader}
			continue
		}
		p.term = term
		n.proposed[index+uint64(i)] = p
	}
}

// ANCHOR_END: propose

// do lets run call f.
func (n *node) do(ctx context.Context, f func(now time.Time)) error {
	done := make(chan struct{})
	select {
	case n.calls <- func(now time.Time) { f(now); close(done) }:
	case <-ctx.Done():
		return errNoLeader
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return errMaybe
	}
}

// ANCHOR: in_touch

// inTouch says whether we've heard from the leader lately, or lead with a majority. A node whose disk is stuck hears nobody, and
// can't even notice that. The caller holds mu.
func (n *node) inTouch() bool { return n.touch.InTouch && time.Since(n.turned) < stuckAfter }

// leads says whether this node leads, and otherwise who does.
func (n *node) leads() (other int, self bool, err error) {
	n.mu.RLock()
	defer n.mu.RUnlock()
	if n.touch.Leader == nobody || !n.inTouch() {
		return nobody, false, errNoLeader
	}
	return n.touch.Leader, n.touch.Leader == n.self, nil
}

// ANCHOR_END: in_touch

// change makes a change, here or at the leader. It returns nil only once a majority has it on the disk.
func (n *node) change(ctx context.Context, c change) (uint64, error) {
	ctx, cancel := context.WithTimeout(ctx, changeLimit)
	defer cancel()
	leader, self, err := n.leads()
	if err != nil {
		return 0, err
	}
	if self {
		return n.changeHere(ctx, c)
	}
	index, err := n.peers.change(ctx, leader, c)
	if err == nil {
		n.reach(ctx, index) // so that whoever asks us next sees the change. If that takes too long, it's still made
	}
	return index, err
}

func (n *node) changeHere(ctx context.Context, c change) (uint64, error) {
	p := proposal{change: c, done: make(chan result, 1)}
	select {
	case n.proposals <- p:
	case <-ctx.Done():
		return 0, errNoLeader
	}
	select {
	case r := <-p.done:
		if r.err == nil && c.Kind == "register" {
			n.do(ctx, func(now time.Time) { n.silence.heard(c.Service, c.ID, now) })
		}
		return r.index, r.err
	case <-ctx.Done():
		return 0, errMaybe
	}
}

// alive passes on that a copy has reported.
func (n *node) alive(ctx context.Context, service, id string) error {
	ctx, cancel := context.WithTimeout(ctx, changeLimit)
	defer cancel()
	leader, self, err := n.leads()
	if err != nil {
		return err
	}
	if !self {
		return n.peers.alive(ctx, leader, change{Service: service, ID: id})
	}
	return n.aliveHere(ctx, service, id)
}

func (n *node) aliveHere(ctx context.Context, service, id string) (err error) {
	if failed := n.do(ctx, func(now time.Time) {
		switch {
		case !n.ready:
			err = errNoLeader
		case n.list.Services[service].find(id) < 0:
			err = errNotListed
		default:
			n.silence.heard(service, id, now)
		}
	}); failed != nil {
		return failed
	}
	return err
}

// ANCHOR: confirmed_read

// ANCHOR: read_anywhere

// confirmedRead returns once this node's list has every change that was confirmed before the call. The leader finds out how far that
// is, and any node can then wait until it's there itself.
func (n *node) confirmedRead(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, changeLimit)
	defer cancel()
	leader, self, err := n.leads()
	if err != nil {
		return err
	}
	if self {
		_, err = n.confirmedHere(ctx)
		return err
	}
	index, err := n.peers.confirmed(ctx, leader)
	if err != nil {
		return err
	}
	return n.reach(ctx, index)
}

// ANCHOR_END: read_anywhere

// reach waits until our list has the entry index.
func (n *node) reach(ctx context.Context, index uint64) error {
	for {
		n.mu.RLock()
		there, news := n.applied >= index, n.news
		n.mu.RUnlock()
		if there {
			return nil
		}
		select {
		case <-news:
		case <-ctx.Done():
			return errNoLeader
		}
	}
}

func (n *node) confirmedHere(ctx context.Context) (index uint64, err error) {
	done := make(chan error, 1)
	if err := n.do(ctx, func(now time.Time) {
		if id, ok := n.raft.read(now); ok {
			n.reads[id] = done
		} else {
			done <- errNoLeader
		}
	}); err != nil {
		return 0, errNoLeader
	}
	select {
	case err = <-done:
	case <-ctx.Done():
		return 0, errNoLeader
	}
	n.mu.RLock()
	defer n.mu.RUnlock()
	return n.applied, err
}

// ANCHOR_END: confirmed_read

// answer is what we say about one service.
type answer struct {
	Service string   `json:"service"`
	Cluster string   `json:"cluster"`
	Version uint64   `json:"version"`
	InTouch bool     `json:"in_touch"`
	Copies  []copyOf `json:"copies"`
}

// ANCHOR: wait

// wait answers as soon as the service has a newer version than after, or when ctx ends. A node that has lost its leader
// answers at once: somebody else may know more.
func (n *node) wait(ctx context.Context, service string, after uint64) answer {
	for {
		n.mu.RLock()
		copies, version := n.list.service(service)
		a, news := answer{service, n.list.Cluster, version, n.inTouch(), copies}, n.news
		n.mu.RUnlock()
		if a.Copies == nil {
			a.Copies = []copyOf{} // [] in JSON, and not null
		}
		if version > after || !a.InTouch {
			return a
		}
		select {
		case <-news:
		case <-time.After(time.Second): // a stuck node has no news about being stuck
		case <-ctx.Done():
			return a
		}
	}
}

// ANCHOR_END: wait

// count is how many copies a service has.
type count struct {
	Service string `json:"service"`
	OK      int    `json:"ok"`
	Unsure  int    `json:"unsure"`
}

func (n *node) counts() []count {
	n.mu.RLock()
	defer n.mu.RUnlock()
	all := []count{}
	for _, name := range slices.Sorted(maps.Keys(n.list.Services)) {
		c := count{Service: name}
		for _, copy := range n.list.Services[name].Copies {
			if copy.State == stateOK {
				c.OK++
			} else {
				c.Unsure++
			}
		}
		if c.OK+c.Unsure > 0 {
			all = append(all, c)
		}
	}
	return all
}
