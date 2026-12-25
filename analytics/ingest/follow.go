package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

const maxBatch = 100_000 // events. One answer of the broker more is possible

// lossMargin is an allowance for events that reached the broker long after they happened.
const lossMargin = int64(time.Hour / time.Microsecond)

var errOther = errors.New("this isn't the broker that we've read from, or it has lost data. If that's right, stop ingest and run " +
	"`ingest restart`: it reads this broker from its oldest event, keeps all files, and notes a loss")

// follower turns the broker's events into files.
type follower struct {
	cfg   config
	fs    fsys
	st    *store
	log   *slog.Logger
	every time.Duration // how long a batch is collected, and how long a quiet partition is asked for news

	seen   *seen
	looked []int64 // for each partition: everything that the broker got before this time is saved
	broker *client // for questions besides reading

	complete atomic.Int64 // published last; 0: never
	counted  atomic.Int64 // since the start, as the others below
	repeats  atomic.Int64
	away     atomic.Int64 // how many partitions can't be read now
}

func newFollower(cfg config, fs fsys, st *store, log *slog.Logger) (*follower, error) {
	f := &follower{cfg: cfg, fs: fs, st: st, log: log, every: time.Second, seen: &seen{}, broker: newClient(cfg)}
	started := time.Now()
	if err := st.each(f.seen.load); err != nil {
		return nil, err
	}
	if f.seen.twice > 0 {
		return nil, fmt.Errorf("%d entries are in the files twice, so every answer about them is wrong", f.seen.twice)
	}
	f.complete.Store(readComplete(fs, filepath.Join(cfg.dir, "complete.json")))
	log.Info("read all files", "accounts", len(f.seen.last), "seconds", time.Since(started).Seconds())
	return f, nil
}

// readComplete returns what was promised last, or 0 if nothing was. A damaged file is no reason to stop: a second later there's a new one.
func readComplete(fs fsys, name string) int64 {
	data, err := readAll(fs, name)
	line, sum, _ := bytes.Cut(data, []byte("\n"))
	if err != nil || string(bytes.TrimSpace(sum)) != fmt.Sprintf("%08x", crc32.ChecksumIEEE(line)) {
		return 0
	}
	var c struct {
		CompleteUntil int64 `json:"complete_until"`
	}
	json.Unmarshal(line, &c) // null stays 0
	return c.CompleteUntil
}

// run reads until parent ends, and saves what it has by then. It returns early only with an error that needs a person.
func (f *follower) run(parent context.Context) error {
	ctx, stop := context.WithCancelCause(parent)
	var running sync.WaitGroup
	defer running.Wait()
	defer stop(nil)
	defer f.broker.close()

	at := f.st.now().Partitions
	if len(at) == 0 { // the first start. If the broker has deleted something already, reading from 0 will tell
		err := f.patiently(ctx, func() error {
			all, err := f.broker.extents(ctx)
			at = make([]partitionInfo, len(all))
			return err
		})
		if err != nil {
			return ended(err)
		}
	}
	f.looked = make([]int64, len(at))
	in := make(chan news)
	for p, from := range at {
		last := p == len(at)-1 // not inside: the loop below replaces at
		running.Go(func() { stop(f.read(ctx, p, last, from, in)) })
	}
	running.Go(func() { stop(f.merge(ctx)) })

	// ANCHOR: loop
	for ctx.Err() == nil {
		b := f.collect(ctx, in, at)
		if err := f.save(ctx, b); err != nil {
			return err
		}
		at, f.looked = b.at, b.looked // only now, when it's saved
		if err := f.publish(); err != nil {
			return err
		}
	}
	// ANCHOR_END: loop
	return ended(context.Cause(ctx))
}

func ended(err error) error {
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

// ANCHOR: collect

// news is what one answer of the broker says about one partition.
type news struct {
	partition int
	events    []event
	at        partitionInfo
	looked    int64 // we have everything that the broker got before this time
	lost      *loss // the broker deleted something before these events
}

type batch struct {
	rows    []row
	at      []partitionInfo
	looked  []int64
	losses  []loss
	changed bool
}

// collect takes what all partitions bring, for a second or until there's enough.
func (f *follower) collect(ctx context.Context, in <-chan news, at []partitionInfo) batch {
	b := batch{at: slices.Clone(at), looked: slices.Clone(f.looked)}
	over := time.After(f.every)
	for len(b.rows) < maxBatch {
		select {
		case n := <-in:
			for _, e := range n.events {
				b.rows = append(b.rows, e.row)
			}
			b.at[n.partition] = n.at
			b.looked[n.partition] = max(b.looked[n.partition], n.looked)
			if n.lost != nil {
				b.losses = append(b.losses, *n.lost)
			}
			b.changed = b.changed || len(n.events) > 0 || n.lost != nil
		case <-over:
			return b
		case <-ctx.Done():
			return b
		}
	}
	return b
}

// ANCHOR_END: collect

// ANCHOR: save

// save puts the events, and how far we've read, into one manifest: either both are there after a crash, or neither.
func (f *follower) save(ctx context.Context, b batch) error {
	ends, err := f.repaired(ctx, b.at)
	if err != nil {
		return err
	}
	if !b.changed && ends == nil && len(f.st.now().Partitions) > 0 {
		return nil
	}
	late, rows := int64(0), b.rows[:0]
	for _, r := range b.rows {
		if !f.seen.take(r) {
			continue
		}
		rows = append(rows, r)
		// ANCHOR: late
		if r.Time < f.complete.Load() {
			late++
		}
		// ANCHOR_END: late
	}
	err = f.st.add(rows, func(m *manifest) {
		m.Partitions = b.at
		m.Losses = append(stillLost(m.Losses, ends, b), b.losses...)
		m.Holes = f.seen.ranges()
		m.Late += late
	})
	f.counted.Add(int64(len(rows)))
	f.repeats.Add(int64(len(b.rows) - len(rows)))
	return err
}

// ANCHOR_END: save

// stillLost drops the losses that were repaired. ends is where the partitions ended when an operator said so just now, or nil.
// If b brings a new loss, the broker may have deleted what was sent again for the older ones. Then an operator has to ask again.
func stillLost(losses []loss, ends []int64, b batch) []loss {
	out := []loss{}
	for _, l := range losses {
		if ends != nil {
			l.ClearAt = ends
		}
		if len(b.losses) > 0 {
			l.ClearAt = nil
		}
		done := l.ClearAt != nil
		for p, end := range l.ClearAt {
			done = done && b.at[p].Next >= end
		}
		if !done {
			out = append(out, l)
		}
	}
	return out
}

// repaired looks for an operator's request, and accepts it by removing it. It returns where the partitions end now: once we've
// read up to there, we have what was sent again. If we die right after it, the request is gone and the loss stays, which is
// the harmless way round.
func (f *follower) repaired(ctx context.Context, at []partitionInfo) ([]int64, error) {
	name := filepath.Join(f.cfg.dir, "repaired")
	request, err := f.fs.OpenFile(name, os.O_RDONLY)
	if err != nil {
		return nil, nil // there's none. Any other problem with the folder will show when we write
	}
	request.Close()
	all, err := f.broker.extents(ctx)
	if errors.As(err, new(awayError)) {
		return nil, nil // the readers complain already, and the request can wait
	}
	if err != nil {
		return nil, err
	}
	ends := make([]int64, len(all))
	for p, e := range all {
		if len(all) != len(at) || e.Next < at[p].Next {
			return nil, errOther
		}
		ends[p] = e.Next
	}
	if err := f.fs.Remove(name); err != nil {
		f.log.Warn("can't remove the request, trying again", "file", name, "err", err)
		return nil, nil
	}
	f.log.Info("losses will be forgotten once everything up to here is saved", "ends", ends)
	return ends, nil
}

// ANCHOR: complete

// publish says up to when everything has probably arrived. For a partition that had nothing new, that's when we asked. For one that
// had, it's when the broker got the last event that we've saved, because the next one can't be older. The slowest partition decides.
//
// shortcut: it compares our clock, the broker's and the ledger's. They must agree within a few seconds, as they do with NTP.
func (f *follower) publish() error {
	until := slices.Min(f.looked) - margin
	if until <= f.complete.Load() {
		return nil
	}
	f.complete.Store(until) // before writing: if that fails halfway, somebody may have read it
	return f.st.publish(until)
}

// ANCHOR_END: complete

// merge keeps the number of files small, while events come in.
func (f *follower) merge(ctx context.Context) error {
	for ctx.Err() == nil {
		merged, err := f.st.mergeOnce()
		if err != nil {
			return fmt.Errorf("merging: %w", err)
		}
		if merged {
			continue
		}
		if err := f.st.tidy(time.Now()); err != nil {
			f.log.Warn("can't remove old files, trying again", "err", err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(f.every):
		}
	}
	return ctx.Err()
}

// patiently tries again while the broker is away, with growing pauses. Only the first partition that fails says so in the log.
func (f *follower) patiently(ctx context.Context, try func() error) error {
	failed := false
	defer func() {
		if failed && f.away.Add(-1) == 0 && ctx.Err() == nil {
			f.log.Info("the broker is back")
		}
	}()
	for pause := f.every / 10; ; pause = min(2*pause, 5*f.every) {
		err := try()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !errors.As(err, new(awayError)) {
			return err
		}
		if !failed && f.away.Add(1) == 1 {
			f.log.Warn("the broker is away, trying again until it's back", "err", err)
		}
		failed = true
		select {
		case <-ctx.Done():
		case <-time.After(pause):
		}
	}
}

// read hands over what one partition brings. A slow one only holds up itself.
func (f *follower) read(ctx context.Context, partition int, last bool, at partitionInfo, out chan<- news) error {
	r := &reader{broker: newClient(f.cfg), wait: f.every, partition: partition, last: last, at: at}
	defer r.broker.close()
	for {
		var n news
		err := f.patiently(ctx, func() (err error) { n, err = r.next(ctx); return err })
		if err != nil {
			return err
		}
		if n.lost != nil {
			f.log.Error("EVENTS LOST: the broker deleted some before we read them", "partition", partition, "going_on_from", n.at.Next-int64(len(n.events)))
		}
		select {
		case out <- n:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

type reader struct {
	broker    *client
	wait      time.Duration
	partition int
	last      bool // of all partitions
	at        partitionInfo
	checked   int64 // the connection on which we last made sure that it's the same broker
	lost      *loss // noticed, but we don't know yet when it ends
}

func (r *reader) next(ctx context.Context) (news, error) {
	for {
		asked := time.Now().UnixMicro()
		events, err := r.broker.fetch(ctx, r.partition, r.at.Next, askBytes, r.wait)
		if errors.As(err, new(awayError)) {
			return news{}, err
		}
		// ANCHOR: reconnected
		// After a new connection, it may be another broker. Waiting for an error isn't enough: when a connection breaks, Go's HTTP
		// client repeats a GET on a new one without telling us. So we count connections.
		if r.checked != r.broker.dials.Load() {
			if err := r.sameBroker(ctx); err != nil {
				return news{}, err
			}
			r.checked = r.broker.dials.Load()
		}
		// ANCHOR_END: reconnected
		if gone := refused(err, "gone"); gone != nil && gone.Oldest > r.at.Next {
			if r.lost == nil {
				r.lost = &loss{Partition: r.partition, From: hourBefore(r.at.Last)}
			}
			r.at.Next = gone.Oldest
			continue
		}
		if refused(err, "beyond_end") != nil || refused(err, "no_partition") != nil {
			return news{}, r.other()
		}
		if err != nil {
			return news{}, err
		}
		// ANCHOR: looked
		n := news{partition: r.partition, events: events, looked: asked, lost: r.lost}
		end := time.Now().UnixMicro() // of a loss, if nothing came after it yet
		if len(events) > 0 {
			end = events[0].Time
			last := events[len(events)-1].lastRead
			r.at = partitionInfo{Next: last.Offset + 1, Last: &last}
			n.looked = min(last.Time, time.Now().UnixMicro())
		}
		// ANCHOR_END: looked
		if n.lost != nil {
			n.lost.To, r.lost = end, nil
		}
		n.at = r.at
		return n, nil
	}
}

func hourBefore(last *lastRead) *int64 {
	if last == nil {
		return nil
	}
	from := last.Time - lossMargin
	return &from
}

// ANCHOR: fingerprint

// sameBroker compares the last event that we've read with what the broker has there now. That it has less than we've read isn't
// enough to recognise another one: it may have grown past our position already.
//
// shortcut: if the event was deleted, there's nothing to compare. Keep an id in the broker's folder if brokers are exchanged after
// ingest was away for days.
func (r *reader) sameBroker(ctx context.Context) error {
	if r.last {
		if _, err := r.broker.extent(ctx, r.partition+1); err == nil {
			return r.other() // it has more partitions
		} else if refused(err, "no_partition") == nil {
			return err
		}
	}
	if r.at.Last == nil {
		return nil
	}
	events, err := r.broker.fetch(ctx, r.partition, r.at.Last.Offset, 1, 0)
	switch {
	case refused(err, "gone") != nil:
		return nil // too old by now. Whether we've missed something, the next read will show
	case errors.As(err, new(*badEvent)), refused(err, "beyond_end") != nil, refused(err, "no_partition") != nil:
		return r.other()
	case err != nil:
		return err
	case len(events) == 0 || events[0].lastRead != *r.at.Last:
		return r.other()
	}
	return nil
}

// ANCHOR_END: fingerprint

func (r *reader) other() error { return fmt.Errorf("partition %d: %w", r.partition, errOther) }

// ANCHOR: restart

// restart accepts another broker: everything from its oldest event on is read, and repeats are recognised as always. What the old
// one had and we didn't read may be lost. It can have got events until now, for all we know.
func restart(ctx context.Context, cfg config, fs fsys) error {
	st, err := openStore(fs, cfg.dir) // refuses while ingest runs
	if err != nil {
		return err
	}
	defer st.close()
	if len(st.now().Partitions) == 0 {
		return errors.New("nothing was read yet, so there's nothing to restart. Just start ingest")
	}
	b := newClient(cfg)
	defer b.close()
	all, err := b.extents(ctx)
	if err != nil {
		return err
	}
	// A request from before must not make us forget the loss that we're about to note.
	if err := fs.Remove(filepath.Join(cfg.dir, "repaired")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return st.add(nil, func(m *manifest) {
		losses := []loss{}
		for _, l := range m.Losses {
			l.ClearAt = nil // it counted the other broker's events
			losses = append(losses, l)
		}
		for p, at := range m.Partitions {
			losses = append(losses, loss{Partition: p, From: hourBefore(at.Last), To: time.Now().UnixMicro()})
		}
		m.Partitions = nil
		for _, e := range all {
			m.Partitions = append(m.Partitions, partitionInfo{Next: e.Oldest})
		}
		m.Losses = losses
	})
}

// ANCHOR_END: restart
