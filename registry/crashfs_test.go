package main

import (
	"bytes"
	"errors"
	"io"
	"maps"
	"math/rand"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sync"
	"testing"
)

// ANCHOR: crashfs

var errCrashed = errors.New("the power is off (simulated)")

// page is how much a disk writes in one piece. A power cut can catch some pages written and others not.
const page = 512

// crashFS is a file system in memory that can lose power. What was synced survives a power cut intact: file data
// through Sync, names through SyncDir. Of the rest, every page may be written, missing or garbage, in any order, and
// every name created, renamed or removed may or may not survive.
type crashFS struct {
	mu      sync.Mutex
	rng     *rand.Rand
	names   map[string]*inode // as programs see them
	durable map[string]*inode // as of the last SyncDir of their folder
	era     int               // goes up at every crash: files opened before it are dead
	down    bool              // the power is off, so everything fails
	opsLeft int               // the power goes off at the change that brings this to 0; 0: never
}

// inode is a file's data, whatever names it has.
type inode struct{ data, synced []byte }

func newCrashFS(seed int64) *crashFS {
	return &crashFS{rng: rand.New(rand.NewSource(seed)), names: map[string]*inode{}, durable: map[string]*inode{}}
}

// cutAfter makes the power go off at the nth change from now. That change and everything after it fail.
func (c *crashFS) cutAfter(n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.opsLeft = n
}

// crash turns the power off, if a cut hasn't already, damages what wasn't synced, and turns it on again:
// a reboot. Files opened before it stay dead; the program must open the file system again.
func (c *crashFS) crash() {
	c.mu.Lock()
	defer c.mu.Unlock()
	names := map[string]*inode{}
	for _, name := range c.allNames() {
		n := c.names[name]
		if d := c.durable[name]; d != n && c.rng.Intn(2) == 0 {
			n = d
		}
		if n != nil {
			names[name] = n
		}
	}
	damaged := map[*inode]bool{}
	for _, name := range slices.Sorted(maps.Keys(names)) { // sorted, so that a seed always does the same
		if n := names[name]; !damaged[n] {
			damaged[n] = true
			n.data = c.damage(n)
			n.synced = slices.Clone(n.data)
		}
	}
	c.names, c.durable = names, maps.Clone(names)
	c.era++
	c.down, c.opsLeft = false, 0
}

// damage returns what a power cut leaves of a file: the synced pages, and of each other page the new
// version, the old one or garbage. The length is anywhere between the old and the new.
func (c *crashFS) damage(n *inode) []byte {
	was, now := n.synced, n.data
	out := make([]byte, max(len(was), len(now)))
	for at := 0; at < len(out); at += page {
		end := min(at+page, len(out))
		oldPage, newPage := pageOf(was, at, end), pageOf(now, at, end)
		if end <= len(was) && end <= len(now) && bytes.Equal(oldPage, newPage) {
			copy(out[at:], newPage)
			continue
		}
		switch c.rng.Intn(3) {
		case 0:
			copy(out[at:], newPage)
		case 1:
			copy(out[at:], oldPage) // zeros where the old file ended
		case 2:
			c.rng.Read(out[at:end])
		}
	}
	lo, hi := min(len(was), len(now)), len(out)
	for i := range lo { // a page that was synced in part keeps that part
		if was[i] == now[i] {
			out[i] = was[i]
		}
	}
	return out[:lo+c.rng.Intn(hi-lo+1)]
}

// ANCHOR_END: crashfs

func pageOf(b []byte, at, end int) []byte {
	p := make([]byte, end-at)
	if at < len(b) {
		copy(p, b[at:min(end, len(b))])
	}
	return p
}

func (c *crashFS) allNames() []string {
	all := maps.Clone(c.names)
	maps.Copy(all, c.durable)
	return slices.Sorted(maps.Keys(all))
}

// change is called with the lock held before anything changes.
func (c *crashFS) change() error {
	if c.down {
		return errCrashed
	}
	if c.opsLeft > 0 {
		c.opsLeft--
		if c.opsLeft == 0 {
			c.down = true
			return errCrashed
		}
	}
	return nil
}

func clean(name string) string { return path.Clean(filepath.ToSlash(name)) }

func (c *crashFS) OpenFile(name string, flag int) (file, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.down {
		return nil, errCrashed
	}
	name = clean(name)
	n := c.names[name]
	switch {
	case n == nil && flag&os.O_CREATE == 0:
		return nil, &os.PathError{Op: "open", Path: name, Err: os.ErrNotExist}
	case n == nil:
		if err := c.change(); err != nil {
			return nil, err
		}
		n = &inode{}
		c.names[name] = n
	case flag&os.O_TRUNC != 0:
		if err := c.change(); err != nil {
			return nil, err
		}
		n.data = nil
	}
	return &crashFile{c: c, n: n, era: c.era}, nil
}

func (c *crashFS) Remove(name string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.change(); err != nil {
		return err
	}
	name = clean(name)
	if c.names[name] == nil {
		return &os.PathError{Op: "remove", Path: name, Err: os.ErrNotExist}
	}
	delete(c.names, name)
	return nil
}

func (c *crashFS) Rename(from, to string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.change(); err != nil {
		return err
	}
	from, to = clean(from), clean(to)
	n := c.names[from]
	if n == nil {
		return &os.PathError{Op: "rename", Path: from, Err: os.ErrNotExist}
	}
	delete(c.names, from)
	c.names[to] = n
	return nil
}

func (c *crashFS) SyncDir(dir string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.change(); err != nil {
		return err
	}
	dir = clean(dir)
	for _, name := range c.allNames() {
		if path.Dir(name) != dir {
			continue
		}
		if n := c.names[name]; n != nil {
			c.durable[name] = n
		} else {
			delete(c.durable, name)
		}
	}
	return nil
}

func (c *crashFS) ReadDir(dir string) ([]string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.down {
		return nil, errCrashed
	}
	dir = clean(dir)
	var list []string
	for _, name := range slices.Sorted(maps.Keys(c.names)) {
		if path.Dir(name) == dir {
			list = append(list, path.Base(name))
		}
	}
	return list, nil
}

// MkdirAll does nothing: folders exist as parts of names.
//
// shortcut: folders themselves can't be lost. The broker makes each one once and never removes it; model them if that changes.
func (c *crashFS) MkdirAll(dir string) error { return nil }

// corrupt changes one byte of a file, synced or not, as a failing disk might.
func (c *crashFS) corrupt(name string, at int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := c.names[clean(name)]
	n.data[at] ^= 0xff
	n.synced[at] ^= 0xff
}

type crashFile struct {
	c   *crashFS
	n   *inode
	era int
}

// lock locks the file system, and says whether this file still works. The caller unlocks.
func (f *crashFile) lock() error {
	f.c.mu.Lock()
	if f.era != f.c.era || f.c.down {
		return errCrashed
	}
	return nil
}

func (f *crashFile) Write(p []byte) (int, error) {
	defer f.c.mu.Unlock()
	if err := f.lock(); err != nil {
		return 0, err
	}
	if err := f.c.change(); err != nil {
		return 0, err
	}
	f.n.data = append(f.n.data, p...)
	return len(p), nil
}

func (f *crashFile) Sync() error {
	defer f.c.mu.Unlock()
	if err := f.lock(); err != nil {
		return err
	}
	if err := f.c.change(); err != nil {
		return err
	}
	f.n.synced = slices.Clone(f.n.data)
	return nil
}

func (f *crashFile) Truncate(size int64) error {
	defer f.c.mu.Unlock()
	if err := f.lock(); err != nil {
		return err
	}
	if err := f.c.change(); err != nil {
		return err
	}
	f.n.data = append(f.n.data[:min(size, int64(len(f.n.data)))], make([]byte, max(0, size-int64(len(f.n.data))))...)
	return nil
}

func (f *crashFile) ReadAt(p []byte, off int64) (int, error) {
	defer f.c.mu.Unlock()
	if err := f.lock(); err != nil {
		return 0, err
	}
	if off >= int64(len(f.n.data)) {
		return 0, io.EOF
	}
	n := copy(p, f.n.data[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (f *crashFile) Size() (int64, error) {
	defer f.c.mu.Unlock()
	if err := f.lock(); err != nil {
		return 0, err
	}
	return int64(len(f.n.data)), nil
}

func (f *crashFile) Close() error { return nil }

func TestCrashFSKeepsWhatWasSynced(t *testing.T) {
	kept, lost := 0, 0
	for seed := int64(0); seed < 200; seed++ {
		c := newCrashFS(seed)
		f, _ := c.OpenFile("d/a", os.O_RDWR|os.O_CREATE)
		c.SyncDir("d")
		synced := bytes.Repeat([]byte("s"), 1000)
		f.Write(synced)
		f.Sync()
		f.Write(bytes.Repeat([]byte("u"), 3000))
		c.OpenFile("d/b", os.O_RDWR|os.O_CREATE) // its name isn't synced
		c.crash()

		if _, err := f.Size(); err != errCrashed {
			t.Fatalf("a file opened before the crash still works: %v", err)
		}
		g, err := c.OpenFile("d/a", os.O_RDWR)
		if err != nil {
			t.Fatal(err)
		}
		size, _ := g.Size()
		got := make([]byte, size)
		g.ReadAt(got, 0)
		if size < 1000 || size > 4000 || !bytes.Equal(got[:1000], synced) {
			t.Fatalf("seed %d: the synced part changed, size %d", seed, size)
		}
		if names, _ := c.ReadDir("d"); len(names) == 2 {
			kept++
		} else {
			lost++
		}
	}
	if kept == 0 || lost == 0 {
		t.Fatalf("a name that wasn't synced was kept %d times and lost %d times; both should happen", kept, lost)
	}
}
