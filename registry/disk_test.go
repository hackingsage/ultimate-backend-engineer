package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// saved is what a disk holds, as a test expects it.
type saved struct {
	vote vote
	snap snapshot
	log  []entry // behind the snapshot
}

func (s saved) equal(o saved) bool {
	return s.vote == o.vote && s.snap.Index == o.snap.Index && s.snap.Term == o.snap.Term && bytes.Equal(s.snap.Data, o.snap.Data) &&
		slices.EqualFunc(s.log, o.log, func(a, b entry) bool { return a.Index == b.Index && a.Term == b.Term && bytes.Equal(a.Data, b.Data) })
}

// String leaves the data out, because it's long.
func (s saved) String() string {
	text := fmt.Sprintf("vote %+v, snapshot %d of term %d, log", s.vote, s.snap.Index, s.snap.Term)
	for _, e := range s.log {
		text += fmt.Sprintf(" %d/%d", e.Index, e.Term)
	}
	return text
}

func (s saved) end() uint64 { return s.snap.Index + uint64(len(s.log)) }

// behind returns the log behind index i, if it has entry i with this term.
func (s saved) behind(i, term uint64) []entry {
	if i > s.snap.Index && i <= s.end() && s.log[i-s.snap.Index-1].Term == term {
		return s.log[i-s.snap.Index:]
	}
	return nil
}

// after returns every state that a power cut may leave while w is saved. The last one is w saved completely.
func (s saved) after(w work) []saved {
	states := []saved{s}
	if w.Vote != nil {
		s.vote = *w.Vote
		states = append(states, s)
	}
	if w.Snapshot != nil {
		s.log = s.behind(w.Snapshot.Index, w.Snapshot.Term)
		s.snap = *w.Snapshot
		states = append(states, s)
		s.log = nil
		states = append(states, s)
	}
	if len(w.Entries) > 0 {
		s.log = slices.Concat(s.log[:w.Entries[0].Index-s.snap.Index-1], w.Entries)
		states = append(states, s)
	}
	return states
}

func openSaved(fs fsys, dir string) (*disk, saved, error) {
	d, v, s, log, err := openDisk(fs, dir)
	return d, saved{v, s, log}, err
}

func mustOpen(t *testing.T, fs fsys, dir string) (*disk, saved) {
	t.Helper()
	d, s, err := openSaved(fs, dir)
	if err != nil {
		t.Fatal(err)
	}
	return d, s
}

// expect opens the folder, checks what's there, and closes it again.
func expect(t *testing.T, fs fsys, dir string, want saved) {
	t.Helper()
	d, got := mustOpen(t, fs, dir)
	d.close()
	if !got.equal(want) {
		t.Fatalf("got  %v\nwant %v", got, want)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// some returns the entries from index from to index to.
func some(from, to, term uint64) []entry {
	var list []entry
	for i := from; i <= to; i++ {
		list = append(list, entry{i, term, fmt.Appendf(nil, "%d in term %d", i, term)})
	}
	return list
}

var aVote = vote{Term: 1, For: 2, State: member}

// ANCHOR: test_power_cuts

// randomStep makes up what a node may do next: save something, or compact.
func randomStep(rng *rand.Rand, s saved, term *uint64) (w work, compact bool) {
	data := func() []byte {
		b := make([]byte, 1+rng.Intn(700)) // often more than one page of the disk
		rng.Read(b)
		return b
	}
	if len(s.log) > 0 && rng.Intn(4) == 0 {
		last := s.log[rng.Intn(len(s.log))]
		return work{Snapshot: &snapshot{last.Index, last.Term, data()}}, true
	}
	if s.vote.State == unknown || rng.Intn(3) == 0 {
		*term++
		w.Vote = &vote{*term, rng.Intn(4) - 1, member}
	}
	base, end := s.snap.Index, s.end()
	if rng.Intn(5) == 0 { // from the leader: an entry that we have, or one of another history, or one that's far ahead
		*term++
		w.Snapshot = &snapshot{base + 1 + uint64(rng.Intn(int(end-base)+4)), *term, data()}
		if len(s.log) > 0 && rng.Intn(3) == 0 {
			same := s.log[rng.Intn(len(s.log))]
			w.Snapshot.Index, w.Snapshot.Term = same.Index, same.Term
		}
		base, end = w.Snapshot.Index, w.Snapshot.Index
	}
	if rng.Intn(4) > 0 {
		from := end + 1
		if end > base && rng.Intn(3) == 0 { // a new leader replaces our last entries
			from = base + 1 + uint64(rng.Intn(int(end-base)))
			*term++
		}
		for i := range uint64(1 + rng.Intn(4)) {
			w.Entries = append(w.Entries, entry{from + i, *term, data()})
		}
	}
	return w, false
}

// TestPowerCuts lets a node do random things, and cuts the power at the 1st change to the disk, then at the 2nd, and so on. What was
// saved must be there, and nothing that was never saved.
func TestPowerCuts(t *testing.T) {
	cuts := 0
	for seed := range int64(60) {
		for cut := 1; ; cut++ {
			if !powerCut(t, seed, cut) {
				break // the node was done before the cut
			}
			cuts++
		}
	}
	t.Logf("%d cuts", cuts)
	if cuts < 2000 {
		t.Fatalf("only %d cuts", cuts)
	}
}

func powerCut(t *testing.T, seed int64, cut int) (happened bool) {
	const dir = "data/a"
	c := newCrashFS(seed*1000 + int64(cut))
	rng, term := rand.New(rand.NewSource(seed)), uint64(1) // the same steps for each cut
	c.cutAfter(cut)
	now := saved{vote: vote{For: nobody}}
	allowed := []saved{now}
	d, _, err := openSaved(c, dir)
	for step := 0; step < 12; step++ {
		if err == nil {
			w, compact := randomStep(rng, now, &term)
			if compact {
				rest := now.behind(w.Snapshot.Index, w.Snapshot.Term)
				allowed = []saved{now, {now.vote, *w.Snapshot, rest}}
				err = d.compact(*w.Snapshot, rest)
			} else {
				allowed = now.after(w)
				err = d.save(w)
			}
		}
		if err == nil {
			now = allowed[len(allowed)-1]
			continue
		}
		if happened || !errors.Is(err, errCrashed) {
			t.Fatalf("seed %d, cut %d: %v", seed, cut, err)
		}
		happened = true
		now = restart(t, c, dir, allowed, seed, cut)
		d, _, err = openSaved(c, dir) // and it goes on with what's there
	}
	if err != nil {
		t.Fatalf("seed %d, cut %d: %v", seed, cut, err)
	}
	c.crash()
	if _, got, err := openSaved(c, dir); err != nil || !got.equal(now) {
		t.Fatalf("seed %d, cut %d: at the end\ngot  %v, %v\nwant %v", seed, cut, got, err, now)
	}
	return happened
}

// restart opens the folder after a cut, and returns what's there.
func restart(t *testing.T, c *crashFS, dir string, allowed []saved, seed int64, cut int) saved {
	if cut%2 == 0 {
		c.crash()
	} else {
		c.down = false // only the node was killed. The system still knows what wasn't synced
	}
	c.cutAfter(1 + cut%7) // opening writes too, so the power may fail again
	_, got, err := openSaved(c, dir)
	if err != nil && !errors.Is(err, errCrashed) {
		t.Fatalf("seed %d, cut %d: %v", seed, cut, err)
	}
	if err == nil { // the node relies on what it was given now, so not even a power cut may change it
		allowed = slices.DeleteFunc(slices.Clone(allowed), func(s saved) bool { return !s.equal(got) })
		if len(allowed) == 0 {
			t.Fatalf("seed %d, cut %d: this was never saved: %v", seed, cut, got)
		}
	}
	c.crash()
	_, got, err = openSaved(c, dir)
	if err != nil {
		t.Fatalf("seed %d, cut %d: %v", seed, cut, err)
	}
	if !slices.ContainsFunc(allowed, got.equal) {
		t.Fatalf("seed %d, cut %d:\ngot %v\nallowed %v", seed, cut, got, allowed)
	}
	return got
}

// ANCHOR_END: test_power_cuts

// contents returns what's in every file, and fsWith makes a disk with such files.
func contents(c *crashFS) map[string][]byte {
	files := map[string][]byte{}
	for name, n := range c.names {
		files[name] = slices.Clone(n.data)
	}
	return files
}

func fsWith(files map[string][]byte) *crashFS {
	c := newCrashFS(1)
	for name, data := range files {
		c.names[name] = &inode{slices.Clone(data), slices.Clone(data)}
	}
	c.durable = maps.Clone(c.names)
	return c
}

// ANCHOR: test_flipped_bits

// TestEveryFlippedBit: a damaged last record looks like a power cut, and is dropped. All other damage is an error, never a wrong entry.
func TestEveryFlippedBit(t *testing.T) {
	c := newCrashFS(1)
	d, _ := mustOpen(t, c, "d")
	must(t, d.save(work{Vote: &aVote, Entries: some(1, 4, 1)}))
	must(t, d.compact(snapshot{2, 1, []byte("list")}, some(3, 4, 1)))
	must(t, d.save(work{Entries: some(5, 6, 1)}))
	size, _ := d.log.Size()
	before := saved{aVote, snapshot{2, 1, []byte("list")}, some(3, 6, 1)}
	must(t, d.save(work{Entries: some(7, 7, 1)}))
	files := contents(c)
	for name, data := range files {
		for bit := range len(data) * 8 {
			c := fsWith(files)
			c.names[name].data[bit/8] ^= 1 << (bit % 8)
			d, got, err := openSaved(c, "d")
			if name == "d/log" && int64(bit/8) >= size {
				if err != nil || !got.equal(before) || d.cut != len(data)-int(size) {
					t.Fatalf("%s, bit %d: got %v, %v", name, bit, got, err)
				}
			} else if !errors.Is(err, errDamaged) {
				t.Fatalf("%s, bit %d: got %v, %v", name, bit, got, err)
			}
		}
	}
}

// ANCHOR_END: test_flipped_bits

func TestReplacedTail(t *testing.T) {
	c := newCrashFS(1)
	d, got := mustOpen(t, c, "d")
	if !got.equal(saved{vote: vote{For: nobody}}) {
		t.Fatalf("a new folder holds %v", got)
	}
	must(t, d.save(work{Vote: &aVote, Entries: some(1, 5, 1)}))
	must(t, d.save(work{Entries: some(3, 3, 2)})) // shorter than what it replaces: 4 and 5 are gone
	expect(t, c, "d", saved{vote: aVote, log: slices.Concat(some(1, 2, 1), some(3, 3, 2))})
	must(t, d.save(work{Entries: some(4, 6, 2)}))
	must(t, d.save(work{Entries: some(1, 1, 3)})) // all of it
	expect(t, c, "d", saved{vote: aVote, log: some(1, 1, 3)})
}

// ANCHOR: test_compact_cut

// TestCompactCut cuts the power at every change while the snapshot and the log are exchanged.
func TestCompactCut(t *testing.T) {
	old := slices.Concat(some(1, 5, 1), some(6, 8, 2))
	for _, test := range []struct {
		name string
		snap snapshot
		ours bool    // compact, not a snapshot from the leader
		rest []entry // behind it, in the end
		left []entry // and after a cut in between
	}{
		{"our own", snapshot{6, 2, []byte("list")}, true, some(7, 8, 2), some(7, 8, 2)},
		{"our own, all of the log", snapshot{8, 2, []byte("list")}, true, nil, nil},
		{"the leader's, and we have its last entry", snapshot{6, 2, []byte("list")}, false, nil, some(7, 8, 2)},
		{"the leader's, from another history", snapshot{6, 3, []byte("list")}, false, nil, nil}, // 7 and 8 must never follow it
		{"the leader's, far ahead", snapshot{20, 3, []byte("list")}, false, nil, nil},
	} {
		done := false
		for cut := 1; !done; cut++ {
			for seed := range int64(20) {
				c := newCrashFS(seed)
				d, _ := mustOpen(t, c, "d")
				must(t, d.save(work{Vote: &aVote, Entries: old}))
				c.cutAfter(cut)
				if test.ours {
					done = d.compact(test.snap, test.rest) == nil
				} else {
					done = d.save(work{Snapshot: &test.snap}) == nil
				}
				c.crash()
				d, got := mustOpen(t, c, "d")
				before := !done && got.equal(saved{aVote, snapshot{}, old})
				after := got.equal(saved{aVote, test.snap, test.rest}) || !done && got.equal(saved{aVote, test.snap, test.left})
				if !before && !after {
					t.Fatalf("%s, cut %d, seed %d: got %v", test.name, cut, seed, got)
				}
				more := some(got.end()+1, got.end()+2, 4)
				must(t, d.save(work{Entries: more}))
				c.crash()
				expect(t, c, "d", saved{got.vote, got.snap, slices.Concat(got.log, more)})
			}
		}
	}
}

// ANCHOR_END: test_compact_cut

// TestMissingFiles: whatever is deleted, the node must not begin as if it had never promised anything.
func TestMissingFiles(t *testing.T) {
	c := newCrashFS(1)
	d, _ := mustOpen(t, c, "d")
	must(t, d.save(work{Vote: &vote{1, nobody, recovering}}))
	must(t, d.save(work{Vote: &aVote, Entries: some(1, 4, 1)}))
	must(t, d.compact(snapshot{2, 1, nil}, some(3, 4, 1)))
	files := contents(c)
	for _, gone := range [][]string{{"vote.json"}, {"log"}, {"snapshot.json"}, {"vote.json", "log"}, {"vote.json", "snapshot.json"}, {"log", "snapshot.json"}} {
		c := fsWith(files)
		for _, name := range gone {
			must(t, c.Remove("d/"+name))
		}
		if _, got, err := openSaved(c, "d"); !errors.Is(err, errDamaged) {
			t.Errorf("without %v: got %v, %v", gone, got, err)
		}
	}
	files["d/log"] = nil
	if _, got, err := openSaved(fsWith(files), "d"); !errors.Is(err, errDamaged) {
		t.Errorf("with an empty log: got %v, %v", got, err)
	}
}

func TestVoteFirst(t *testing.T) {
	c := newCrashFS(1)
	d, _ := mustOpen(t, c, "d")
	must(t, d.save(work{})) // nothing to save is fine
	if err := d.save(work{Entries: some(1, 1, 1)}); err != errNoVote {
		t.Fatalf("entries without a vote: %v", err)
	}
	expect(t, c, "d", saved{vote: vote{For: nobody}})
}

// TestFirstErrorIsFinal: after one failure, the disk refuses everything, even if it would work again.
func TestFirstErrorIsFinal(t *testing.T) {
	c := newCrashFS(1)
	d, _ := mustOpen(t, c, "d")
	must(t, d.save(work{Vote: &aVote}))
	gap := d.save(work{Entries: some(2, 2, 1)}) // entry 1 is missing
	if gap == nil {
		t.Fatal("saved a log with a gap")
	}
	if err := d.save(work{Entries: some(1, 1, 1)}); err != gap {
		t.Fatalf("save after the error: %v", err)
	}
	if err := d.compact(snapshot{1, 1, nil}, nil); err != gap {
		t.Fatalf("compact after the error: %v", err)
	}
	expect(t, c, "d", saved{vote: aVote})
}

// TestRealDisk does everything once with real files. Windows is strict about replacing and cutting open ones.
func TestRealDisk(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data", "a")
	d, _ := mustOpen(t, osFS{}, dir)
	must(t, d.save(work{Vote: &aVote, Entries: some(1, 5, 1)}))
	must(t, d.compact(snapshot{3, 1, []byte("list")}, some(4, 5, 1)))
	must(t, d.save(work{Entries: some(5, 7, 2)}))
	must(t, d.close())
	if err := d.save(work{}); err != errDiskClosed {
		t.Fatalf("after close: %v", err)
	}
	want := saved{aVote, snapshot{3, 1, []byte("list")}, slices.Concat(some(4, 4, 1), some(5, 7, 2))}
	expect(t, osFS{}, dir, want)

	f, err := os.OpenFile(filepath.Join(dir, "log"), os.O_WRONLY|os.O_APPEND, 0)
	must(t, err)
	_, err = f.WriteString("half a record")
	must(t, errors.Join(err, f.Close()))
	d, got := mustOpen(t, osFS{}, dir)
	if !got.equal(want) || d.cut != len("half a record") {
		t.Fatalf("got %v, and %d bytes were cut", got, d.cut)
	}
	must(t, d.save(work{Entries: some(8, 8, 2), Snapshot: &snapshot{7, 2, nil}}))
	must(t, d.close())
	d, got = mustOpen(t, osFS{}, dir)
	must(t, d.close())
	if !reflect.DeepEqual(got, saved{aVote, snapshot{7, 2, nil}, some(8, 8, 2)}) {
		t.Fatalf("got %v", got)
	}
}

// TestOneProcess: two processes with one folder would be one node that votes twice.
func TestOneProcess(t *testing.T) {
	if dir := os.Getenv("DISK_DIR"); dir != "" { // we're the other process
		d, _, err := openSaved(osFS{}, dir)
		if err != nil {
			fmt.Println("refused:", err)
			return
		}
		fmt.Println("open")
		io.Copy(io.Discard, os.Stdin) // until it's killed
		d.close()
		return
	}
	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestOneProcess$")
	cmd.Env = append(os.Environ(), "DISK_DIR="+dir)
	_, err := cmd.StdinPipe()
	must(t, err)
	out, err := cmd.StdoutPipe()
	must(t, err)
	must(t, cmd.Start())
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	if said, _ := bufio.NewReader(out).ReadString('\n'); strings.TrimSpace(said) != "open" {
		t.Fatalf("the other process says %q", said)
	}
	if _, _, err := openSaved(osFS{}, dir); !errors.Is(err, errLocked) {
		t.Fatalf("a second process got %v", err)
	}
	cmd.Process.Kill()
	cmd.Wait()
	d, _ := mustOpen(t, osFS{}, dir) // a killed process leaves no lock behind
	if _, _, err := openSaved(osFS{}, dir); !errors.Is(err, errLocked) {
		t.Fatalf("a second disk in the same process got %v", err)
	}
	must(t, d.close())
	expect(t, osFS{}, dir, saved{vote: vote{For: nobody}})
}
