package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"runtime/debug"
	"sync"
	"time"
)

// ANCHOR: handler

// jobHandler does one job. It can run twice for the same job, so it must be safe to repeat.
// When ctx ends, the job may already belong to another worker: stop at once.
type jobHandler func(ctx context.Context, j leasedJob) error

// permanent marks an error that a retry can't fix.
type permanent struct{ error }

func (p permanent) Unwrap() error { return p.error }

func forGood(err error) error {
	if err == nil {
		return nil
	}
	return permanent{err}
}

// ANCHOR_END: handler

type worker struct {
	client      *client
	queue, name string
	slots       int // how many jobs may run at once
	handlers    map[string]jobHandler
	log         *slog.Logger
}

// ANCHOR: run
const longPoll = 20 * time.Second

// run does jobs until ctx ends, then lets the ones in progress finish.
func (w *worker) run(ctx context.Context) error {
	if w.slots < 1 {
		return errors.New("a worker needs at least one slot")
	}
	free := w.slots
	finished := make(chan struct{}, w.slots)
	var running sync.WaitGroup
	defer running.Wait()
	for ctx.Err() == nil {
		if free == 0 {
			select {
			case <-finished:
				free++
			case <-ctx.Done():
				continue
			}
		}
		for len(finished) > 0 {
			<-finished
			free++
		}
		// Never take a job that has to wait here for a slot: its lease would be running out meanwhile.
		leases, err := w.client.lease(ctx, w.queue, w.name, min(free, 100), longPoll)
		if err != nil && ctx.Err() == nil {
			w.log.Error("can't get jobs", "error", err.Error())
			select { // about a second, but not the same for all workers, or they would all come back at once
			case <-time.After(time.Second/2 + rand.N(time.Second)):
			case <-ctx.Done():
			}
		}
		for _, l := range leases {
			free--
			running.Go(func() {
				defer func() { finished <- struct{}{} }()
				w.do(context.WithoutCancel(ctx), l) // being told to stop must not end the jobs in progress
			})
		}
	}
	return nil
}

// ANCHOR_END: run

var errLeaseEnding = errors.New("the lease could not be renewed in time")

// ANCHOR: do

// do runs one job and reports how it went. Its context ends when we may no longer hold the lease.
func (w *worker) do(ctx context.Context, l lease) {
	log := w.log.With("job", l.Job.ID, "kind", l.Job.Kind, "attempt", l.Job.Attempt)
	lasts := time.Duration(l.LeaseSeconds) * time.Second
	ctx, end := context.WithCancelCause(ctx)
	defer end(nil)
	// This first time we count from the answer, not from the request: a long poll may have been sent 20 seconds before
	// the job existed. The answer's way back to us is what the margin in usable is for.
	deadline := time.AfterFunc(usable(lasts), func() { end(errLeaseEnding) })
	defer deadline.Stop()

	renewing, stopRenewing := context.WithCancel(ctx)
	go w.keepLease(renewing, l.Token, lasts, deadline, end)
	result := w.handle(ctx, l.Job)
	stopRenewing() // what is left of the lease is enough to report

	if err := w.report(ctx, l.Token, lasts, result); err != nil {
		log.Error("not reported, so the job may run again", "error", err.Error())
	} else if result != nil {
		log.Warn("job failed", "error", result.Error())
	} else {
		log.Info("job done")
	}
}

// usable is the part of a lease that we dare to use. The rest is a margin, for delays we can't see.
func usable(lease time.Duration) time.Duration { return lease - lease/6 }

// keepLease renews the lease every third of its length. Each success moves the deadline; if none comes, the deadline passes.
func (w *worker) keepLease(ctx context.Context, token string, lasts time.Duration, deadline *time.Timer, end context.CancelCauseFunc) {
	wait := lasts / 3
	for {
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return
		}
		// The queue counts from some moment between now and its answer. Only "now" is sure not to be too late.
		sent := time.Now()
		try, cancel := context.WithTimeout(ctx, lasts/3) // one stuck request must not use up the whole lease
		length, err := w.client.renew(try, token)
		cancel()
		switch {
		case err == nil:
			lasts = length // the queue may have been restarted with another setting
			deadline.Reset(time.Until(sent.Add(usable(lasts))))
			wait = time.Until(sent.Add(lasts / 3))
		case errors.Is(err, errLeaseLost):
			end(err)
			return
		default:
			wait = lasts / 20
		}
	}
}

// ANCHOR_END: do

// ANCHOR: handle

// handle calls the job's handler. A panic there would end the whole program, and every other job in it.
func (w *worker) handle(ctx context.Context, j leasedJob) (err error) {
	defer func() {
		if v := recover(); v != nil {
			w.log.Error("panic", "job", j.ID, "panic", v, "stack", string(debug.Stack()))
			err = fmt.Errorf("panic: %v", v)
		}
	}()
	h := w.handlers[j.Kind]
	if h == nil {
		return forGood(fmt.Errorf("this worker doesn't know the kind %q", j.Kind))
	}
	return h(ctx, j)
}

// report tells the queue how the job went, and tries again while the lease lasts.
func (w *worker) report(ctx context.Context, token string, lasts time.Duration, result error) error {
	for ctx.Err() == nil {
		try, cancel := context.WithTimeout(ctx, lasts/3)
		var err error
		if result == nil {
			err = w.client.complete(try, token)
		} else {
			var p permanent
			err = w.client.fail(try, token, result.Error(), errors.As(result, &p))
		}
		cancel()
		if err == nil || !temporary(err) {
			return err
		}
		select {
		case <-time.After(lasts / 20):
		case <-ctx.Done():
		}
	}
	return context.Cause(ctx)
}

// ANCHOR_END: handle
