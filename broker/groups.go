package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

var (
	errRejoin   = errors.New("not a member of this generation: join again")
	errNotOwner = errors.New("that partition belongs to another member")
	errTopics   = errors.New("the group reads other topics")
	errInvalid  = errors.New("invalid") // a mistake of the client's; the server answers 422
)

// Group names become file names, so only harmless characters.
var groupName = regexp.MustCompile(`^[a-z0-9._-]{1,100}$`) // lower case: on Windows, group-A.json and group-a.json are one file

// ANCHOR: state

// groups shares the partitions of topics among the members of each group, and keeps the groups' progress.
// It has no clock and no goroutines: every call says what time it is.
type groups struct {
	mu      sync.Mutex // shortcut: one lock, held while saving, so a slow disk delays every group; enough for a few groups
	fs      fsys
	dir     string
	timeout time.Duration
	groups  map[string]*group
}

type group struct {
	// Saved.
	Generation int64                    // goes up whenever the members change, and at every start; never repeats
	Progress   map[string]map[int]int64 // topic → partition → the next offset to read

	// Not saved: after a restart, every member joins again.
	topics  map[string]int       // topic → number of partitions, as the first member asked
	members map[string]time.Time // member → when we last heard from it
}

type assignment struct {
	Generation int64            `json:"generation"`
	Partitions map[string][]int `json:"partitions"` // topic → partitions
}

// ANCHOR_END: state

func newGroup() *group {
	return &group{Progress: map[string]map[int]int64{}, members: map[string]time.Time{}}
}

// ANCHOR: open

// openGroups reads the saved groups, and raises each one's generation before anybody can join.
// A member from before the restart can't know the new number, so it must join again.
func openGroups(fs fsys, dir string, timeout time.Duration) (*groups, error) {
	if err := fs.MkdirAll(dir); err != nil {
		return nil, err
	}
	names, err := fs.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	g := &groups{fs: fs, dir: dir, timeout: timeout, groups: map[string]*group{}}
	for _, n := range names {
		name, ok := strings.CutPrefix(n, "group-")
		name, ok2 := strings.CutSuffix(name, ".json")
		if !ok || !ok2 {
			continue // a .tmp file left by a crash: what it holds was never confirmed
		}
		gr, err := g.load(n)
		if err != nil {
			// A saved file is complete, because it's synced before it gets its name. If it's damaged anyway, the disk
			// broke its promise; starting from generation 0 could let a frozen member commit, so we stop.
			return nil, fmt.Errorf("group %s: %w", name, err)
		}
		if err := g.save(name, gr.Generation+1, gr.Progress); err != nil {
			return nil, err
		}
		gr.Generation++
		g.groups[name] = gr
	}
	return g, nil
}

// ANCHOR_END: open

func (g *groups) load(n string) (*group, error) {
	f, err := g.fs.OpenFile(filepath.Join(g.dir, n), os.O_RDONLY)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	size, err := f.Size()
	if err != nil {
		return nil, err
	}
	data := make([]byte, size)
	if _, err := f.ReadAt(data, 0); err != nil {
		return nil, err
	}
	gr := newGroup()
	if err := json.Unmarshal(data, gr); err != nil {
		return nil, err
	}
	return gr, nil
}

// ANCHOR: save

// save writes a group's file so that a crash leaves either the old file or the new one, never half of one:
// the new one is written under another name, synced, and only then renamed.
func (g *groups) save(name string, generation int64, progress map[string]map[int]int64) error {
	data, err := json.Marshal(group{Generation: generation, Progress: progress})
	if err != nil {
		return err
	}
	path := filepath.Join(g.dir, "group-"+name+".json")
	f, err := g.fs.OpenFile(path+".tmp", os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		// Without this, the rename could reach the disk before the data, and a power cut would leave an empty file
		// under the real name, with the old generation gone.
		err = f.Sync()
	}
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err := g.fs.Rename(path+".tmp", path); err != nil {
		return err
	}
	return g.fs.SyncDir(g.dir)
}

// ANCHOR_END: save

// lookup returns the group, or nil if nobody ever joined it.
func (g *groups) lookup(name string) (*group, error) {
	if !groupName.MatchString(name) {
		return nil, fmt.Errorf("%w: group name %q: use 1 to 100 letters, digits, dots, dashes and underscores", errInvalid, name)
	}
	return g.groups[name], nil
}

// ANCHOR: expire

// expire removes the members that have been silent for too long. That's where a frozen member loses its partitions.
func (g *groups) expire(name string, gr *group, now time.Time) error {
	alive := maps.Clone(gr.members)
	maps.DeleteFunc(alive, func(_ string, heard time.Time) bool { return now.Sub(heard) > g.timeout })
	if len(alive) == len(gr.members) {
		return nil
	}
	return g.change(name, gr, alive)
}

// ANCHOR_END: expire

// ANCHOR: change

// change gives the group new members, and a new generation. The generation is on disk before anybody learns it,
// so that a crash can't make the same number come back.
func (g *groups) change(name string, gr *group, members map[string]time.Time) error {
	if err := g.save(name, gr.Generation+1, gr.Progress); err != nil {
		return err
	}
	gr.Generation++
	gr.members = members
	return nil
}

// ANCHOR_END: change

// ANCHOR: assign

// assign deals the partitions out like cards: every partition of every topic, in order, to the members sorted by name.
// Each partition gets exactly one owner, and nobody gets two more than another.
func (gr *group) assign(member string) map[string][]int {
	members := slices.Sorted(maps.Keys(gr.members))
	mine := map[string][]int{}
	i := 0
	for _, topic := range slices.Sorted(maps.Keys(gr.topics)) {
		for p := range gr.topics[topic] {
			if members[i%len(members)] == member {
				mine[topic] = append(mine[topic], p)
			}
			i++
		}
	}
	return mine
}

// ANCHOR_END: assign

// ANCHOR: join

func (g *groups) join(group, member string, topics map[string]int, now time.Time) (assignment, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if member == "" || len(member) > 200 || len(topics) == 0 {
		return assignment{}, fmt.Errorf("%w: a member needs a name of up to 200 bytes, and topics", errInvalid)
	}
	for _, n := range topics {
		if n < 1 {
			return assignment{}, fmt.Errorf("%w: a topic has at least one partition", errInvalid)
		}
	}
	gr, err := g.lookup(group)
	if err != nil {
		return assignment{}, err
	}
	if gr == nil {
		gr = newGroup()
		g.groups[group] = gr
	}
	if err := g.expire(group, gr, now); err != nil {
		return assignment{}, err
	}
	if len(gr.members) > 0 && !maps.Equal(gr.topics, topics) {
		return assignment{}, errTopics
	}
	if _, known := gr.members[member]; !known {
		members := maps.Clone(gr.members)
		members[member] = now
		if err := g.change(group, gr, members); err != nil {
			return assignment{}, err
		}
		gr.topics = maps.Clone(topics)
	}
	gr.members[member] = now
	return assignment{gr.Generation, gr.assign(member)}, nil
}

// ANCHOR_END: join

// ANCHOR: heartbeat
func (g *groups) heartbeat(group, member string, generation int64, now time.Time) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	gr, err := g.lookup(group)
	if err != nil || gr == nil {
		return cmp.Or(err, errRejoin)
	}
	if err := g.expire(group, gr, now); err != nil {
		return err
	}
	if _, known := gr.members[member]; !known || generation != gr.Generation {
		return errRejoin
	}
	gr.members[member] = now
	return nil
}

// ANCHOR_END: heartbeat

func (g *groups) leave(group, member string, now time.Time) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	gr, err := g.lookup(group)
	if err != nil || gr == nil {
		return err
	}
	if err := g.expire(group, gr, now); err != nil {
		return err
	}
	if _, known := gr.members[member]; !known {
		return nil
	}
	members := maps.Clone(gr.members)
	delete(members, member)
	return g.change(group, gr, members)
}

// ANCHOR: commit

// commit saves a member's progress. It's refused unless the member is in the current generation and owns every
// partition it names: a member that was frozen while its partitions were given away must not overwrite the new owner's progress.
func (g *groups) commit(group, member string, generation int64, progress map[string]map[int]int64) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	// No expiry here: a late member's commit is safe until somebody else gets its partitions, and that takes a
	// heartbeat or a join, which expire it first.
	gr, err := g.lookup(group)
	if err != nil || gr == nil {
		return cmp.Or(err, errRejoin)
	}
	if _, known := gr.members[member]; !known || generation != gr.Generation {
		return errRejoin
	}
	mine := gr.assign(member)
	next := map[string]map[int]int64{}
	for topic, ps := range gr.Progress {
		next[topic] = maps.Clone(ps)
	}
	for topic, ps := range progress {
		for p, offset := range ps {
			if !slices.Contains(mine[topic], p) {
				return fmt.Errorf("%s/%d: %w", topic, p, errNotOwner)
			}
			if offset < 0 {
				return fmt.Errorf("%w: %s/%d: offset %d is negative", errInvalid, topic, p, offset)
			}
			if next[topic] == nil {
				next[topic] = map[int]int64{}
			}
			next[topic][p] = offset
		}
	}
	// Confirmed only once it's on disk.
	if err := g.save(group, gr.Generation, next); err != nil {
		return err
	}
	gr.Progress = next
	return nil
}

// ANCHOR_END: commit

func (g *groups) progress(group string) map[string]map[int]int64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	copied := map[string]map[int]int64{}
	if gr := g.groups[group]; gr != nil {
		for topic, ps := range gr.Progress {
			copied[topic] = maps.Clone(ps)
		}
	}
	return copied
}
