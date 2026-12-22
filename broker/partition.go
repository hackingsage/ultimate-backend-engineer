package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// retention says when a partition starts a new segment, and when it forgets old ones.
type retention struct {
	MaxAge       time.Duration // a segment goes once its newest record is older
	MaxBytes     int64         // the oldest segments go while the partition is larger
	SegmentBytes int64         // a new segment starts once the last one is this large
}

var defaultRetention = retention{MaxAge: 7 * 24 * time.Hour, MaxBytes: 1 << 30, SegmentBytes: 64 << 20}

// goneError: the records asked for were forgotten. Oldest is the first one that's still there.
type goneError struct{ Oldest int64 }

func (e goneError) Error() string { return fmt.Sprintf("gone: the oldest offset kept is %d", e.Oldest) }

var errClosed = errors.New("closed")

// ANCHOR: partition

// partition is a log of records, kept in segment files in one folder.
type partition struct {
	fs     fsys
	dir    string
	limits retention
	cut    int64 // how many bytes opening cut from the end, for the log

	// sync makes written data safe. Only a test changes it, to show what's lost without it (version C).
	sync func(file) error

	requests chan *request
	stop     chan struct{} // closed by close
	stopped  chan struct{} // closed by the writer when it's done
	closing  sync.Once

	mu       sync.Mutex
	segments []*segment    // oldest first; the writer appends to the last one
	news     chan struct{} // closed and replaced whenever records are confirmed
}

// request is one append, waiting for the writer.
type request struct {
	batch []record
	first int64
	err   error
	done  chan struct{}
}

// ANCHOR_END: partition

// ANCHOR: open_partition

// openPartition opens the partition in dir, or starts an empty one. It repairs the end of the last segment,
// and refuses damage anywhere before it.
func openPartition(fs fsys, dir string, limits retention) (*partition, error) {
	if err := fs.MkdirAll(dir); err != nil {
		return nil, err
	}
	names, err := fs.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var bases []int64
	for _, name := range names {
		if digits, ok := strings.CutSuffix(name, ".log"); ok {
			if base, err := strconv.ParseInt(digits, 10, 64); err == nil {
				bases = append(bases, base)
			}
		}
	}
	slices.Sort(bases)

	p := &partition{fs: fs, dir: dir, limits: limits, sync: file.Sync, requests: make(chan *request),
		stop: make(chan struct{}), stopped: make(chan struct{}), news: make(chan struct{})}
	for i, base := range bases {
		s, cut, err := openSegment(fs, segmentName(dir, base), base, i == len(bases)-1)
		if err == nil && i > 0 && base != p.segments[i-1].next {
			s.f.Close()
			err = fmt.Errorf("%w: %s should start at offset %d", errDamaged, s.name, p.segments[i-1].next)
		}
		if err != nil {
			p.closeFiles()
			return nil, err
		}
		p.segments = append(p.segments, s)
		p.cut = cut
	}
	if len(p.segments) == 0 {
		s, err := p.newSegment(0)
		if err != nil {
			return nil, err
		}
		p.segments = append(p.segments, s)
	}
	go p.write()
	return p, nil
}

// newSegment creates an empty segment, and makes its name safe.
func (p *partition) newSegment(base int64) (*segment, error) {
	name := segmentName(p.dir, base)
	f, err := p.fs.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_TRUNC)
	if err != nil {
		return nil, err
	}
	if err := p.fs.SyncDir(p.dir); err != nil {
		f.Close()
		return nil, err
	}
	return &segment{name: name, base: base, f: f, next: base}, nil
}

// ANCHOR_END: open_partition

// ANCHOR: append

// append adds a batch of records, one after the other, and returns the offset of the first. It returns
// once they're synced.
//
// If ctx ends first, it returns ctx's error, but the records may still be saved. A producer that tries
// again then makes a duplicate. That's better than a loss.
func (p *partition) append(ctx context.Context, batch []record) (first int64, err error) {
	for _, r := range batch {
		if len(r.Key)+len(r.Value) > maxRecord {
			return 0, errTooLarge
		}
	}
	r := &request{batch: batch, done: make(chan struct{})}
	select {
	case p.requests <- r:
	case <-ctx.Done():
		return 0, ctx.Err()
	case <-p.stop:
		return 0, errClosed
	}
	select {
	case <-r.done:
		return r.first, r.err
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

// ANCHOR_END: append

// ANCHOR: writer

// write is the partition's one writer. It takes every request that's waiting, writes them all, syncs once,
// and then answers them all. While it syncs, new requests wait, and then share the next sync.
//
// After a failed write or sync, it fails everything: what's in the file is now unknown. Opening the
// partition again repairs it.
func (p *partition) write() {
	defer close(p.stopped)
	var failed error
	for {
		var reqs []*request
		select {
		case r := <-p.requests:
			reqs = append(reqs, r)
		case <-p.stop:
			return
		}
		for waiting := true; waiting; {
			select {
			case r := <-p.requests:
				reqs = append(reqs, r)
			default:
				waiting = false
			}
		}
		if failed == nil {
			failed = p.writeAll(reqs)
		}
		for _, r := range reqs {
			if failed != nil {
				r.err = failed
			}
			close(r.done)
		}
	}
}

// writeAll writes the requests' records, each batch whole in one segment.
func (p *partition) writeAll(reqs []*request) error {
	p.mu.Lock()
	s := p.segments[len(p.segments)-1]
	p.mu.Unlock()
	now := time.Now()
	var buf []byte
	var sizes []int64
	next, size := s.next, s.size // only this goroutine changes them
	for _, r := range reqs {
		if size >= p.limits.SegmentBytes {
			// The old segment must be synced before the new one exists. Otherwise, after a power cut, the
			// damage at its end would look like damage in the middle.
			if err := p.flush(s, buf, sizes, now); err != nil {
				return err
			}
			var err error
			if s, err = p.newSegment(next); err != nil {
				return err
			}
			p.mu.Lock()
			p.segments = append(p.segments, s)
			p.mu.Unlock()
			buf, sizes, size = buf[:0], sizes[:0], 0
		}
		r.first = next
		for _, rec := range r.batch {
			rec.Offset, rec.Time = next, now
			before := len(buf)
			buf = appendRecord(buf, rec)
			sizes = append(sizes, int64(len(buf)-before))
			next, size = next+1, size+int64(len(buf)-before)
		}
	}
	return p.flush(s, buf, sizes, now)
}

// flush writes buf at the end of s and syncs. Only then do readers see the records.
func (p *partition) flush(s *segment, buf []byte, sizes []int64, now time.Time) error {
	if len(buf) == 0 {
		return nil
	}
	if _, err := s.f.Write(buf); err != nil {
		return err
	}
	if err := p.sync(s.f); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, size := range sizes {
		s.add(size, now)
	}
	close(p.news)
	p.news = make(chan struct{})
	return nil
}

// ANCHOR_END: writer

// ANCHOR: read

// read returns confirmed records from offset on, up to maxBytes but at least one if there is one.
// It stops at the end of a segment: the caller asks again.
//
// shortcut: readers hold the lock while they read the disk, so the writer waits to confirm. Fine for a few
// readers; read outside the lock, with files that can't be closed underneath, if many read at once.
func (p *partition) read(offset int64, maxBytes int) ([]record, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if oldest := p.segments[0].base; offset < oldest {
		return nil, goneError{oldest}
	}
	i := sort.Search(len(p.segments), func(i int) bool { return p.segments[i].base > offset }) - 1
	return p.segments[i].read(offset, maxBytes)
}

// wait returns true once there's a confirmed record at offset, or false when ctx ends first.
func (p *partition) wait(ctx context.Context, offset int64) bool {
	for {
		p.mu.Lock()
		there, news := offset < p.segments[len(p.segments)-1].next, p.news
		p.mu.Unlock()
		if there {
			return true
		}
		select {
		case <-news:
		case <-ctx.Done():
			return false
		}
	}
}

// oldest is the offset of the first record still kept.
func (p *partition) oldest() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.segments[0].base
}

// next is the offset that the next record will get.
func (p *partition) next() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.segments[len(p.segments)-1].next
}

// ANCHOR_END: read

// ANCHOR: forget

// forget deletes the oldest segments while they're too old or the partition is too large, but never the last
// one. It returns how many it deleted.
//
// Each removal is made safe before the next. Otherwise a power cut could bring back an old segment but not
// the one after it, and leave a gap.
func (p *partition) forget(now time.Time) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	var total int64
	for _, s := range p.segments {
		total += s.size
	}
	n := 0
	for len(p.segments) > 1 {
		s := p.segments[0]
		if now.Sub(s.newest) <= p.limits.MaxAge && total <= p.limits.MaxBytes {
			break
		}
		s.f.Close() // first, because Windows can't remove an open file
		err := p.fs.Remove(s.name)
		p.segments = p.segments[1:]
		total -= s.size
		n++
		if err == nil {
			err = p.fs.SyncDir(p.dir)
		}
		if err != nil {
			return n // the file may come back at the next start, whole and before the others: nothing is wrong
		}
	}
	return n
}

// ANCHOR_END: forget

// close stops the writer and closes the files. Appends that wait get errClosed.
func (p *partition) close() {
	p.closing.Do(func() {
		close(p.stop)
		<-p.stopped
		p.mu.Lock()
		defer p.mu.Unlock()
		p.closeFiles()
	})
}

func (p *partition) closeFiles() {
	for _, s := range p.segments {
		s.f.Close()
	}
}
