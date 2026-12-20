package main

import (
	"context"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
)

// wakeChannel is the Postgres notification channel. The message is the queue's name.
const wakeChannel = "queue_jobs"

// ANCHOR: waker
// waker tells waiting requests that their queue may have a new job.
type waker struct {
	mu        sync.Mutex
	waiting   map[string]chan struct{} // by queue; closed to wake everybody who waits on it. shortcut: a name is kept until its queue gets a job, clean up if workers ever ask for made-up queues
	listening atomic.Bool
}

// wait returns a channel that closes at the next wake-up for this queue.
func (w *waker) wait(queue string) <-chan struct{} {
	w.mu.Lock()
	defer w.mu.Unlock()
	ch := w.waiting[queue]
	if ch == nil {
		ch = make(chan struct{})
		w.waiting[queue] = ch
	}
	return ch
}

func (w *waker) wake(queue string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if ch := w.waiting[queue]; ch != nil {
		close(ch)
		delete(w.waiting, queue)
	}
}

// ANCHOR_END: waker

// ANCHOR: listen
// listen passes on Postgres notifications, whichever copy of the service they come from. It needs a
// connection of its own, because notifications arrive on the connection that asked for them.
func (a *App) listen(ctx context.Context) error {
	conn, err := pgx.ConnectConfig(ctx, a.pool.Config().ConnConfig)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	if _, err := conn.Exec(ctx, "listen "+wakeChannel); err != nil {
		return err
	}
	a.wake.listening.Store(true)
	defer a.wake.listening.Store(false)
	for {
		n, err := conn.WaitForNotification(ctx)
		if err != nil {
			return err // runBackground starts it again
		}
		a.wake.wake(n.Payload)
	}
}

// ANCHOR_END: listen

const maxWait = 20 // seconds

// ANCHOR: long_poll
// takeLeases answers as soon as there is a job, or with an empty list when the wait is over.
func (a *App) takeLeases(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		Queue       string `json:"queue"`
		Worker      string `json:"worker"`
		Max         int    `json:"max"`
		WaitSeconds int    `json:"wait_seconds"`
	}
	if err := decode(w, r, &req); err != nil {
		return err
	}
	if !goodName.MatchString(req.Queue) || len(req.Worker) < 1 || len(req.Worker) > 100 ||
		req.Max < 1 || req.Max > 100 || req.WaitSeconds < 0 || req.WaitSeconds > maxWait {
		return fail(http.StatusUnprocessableEntity, "invalid_lease_request",
			"send a queue, a worker name of 1 to 100 bytes, max from 1 to 100 and wait_seconds from 0 to 20")
	}
	over := time.After(time.Duration(req.WaitSeconds) * time.Second)
	for {
		woken := a.wake.wait(req.Queue) // before looking, so that a job added in between isn't missed
		leases, err := a.claim(r.Context(), req.Queue, req.Worker, req.Max)
		if err != nil {
			return err
		}
		if len(leases) > 0 || req.WaitSeconds == 0 {
			return writeJSON(w, http.StatusOK, map[string]any{"leases": leases})
		}
		select {
		case <-woken:
		case <-time.After(a.pollEvery): // for delayed jobs and retries, and in case a notification got lost
		case <-over:
			req.WaitSeconds = 0 // one last look
		case <-a.closing:
			req.WaitSeconds = 0
		case <-r.Context().Done():
			return r.Context().Err() // nobody is there to take a job
		}
	}
}

// ANCHOR_END: long_poll

// runBackground runs everything that isn't a request, until ctx ends.
func (a *App) runBackground(ctx context.Context) {
	var wg sync.WaitGroup
	wg.Go(func() {
		a.every(ctx, time.Second, "expire leases", func(ctx context.Context) error {
			_, err := a.expireLeases(ctx)
			return err
		})
	})
	wg.Go(func() { a.every(ctx, time.Second, "run schedules", a.runSchedules) })
	wg.Go(func() { a.every(ctx, time.Minute, "retire old jobs", a.retireOld) })
	wg.Go(func() {
		a.every(ctx, time.Hour, "delete old jobs", func(ctx context.Context) error {
			_, err := a.deleteOld(ctx)
			return err
		})
	})
	wg.Go(func() {
		for ctx.Err() == nil {
			if err := a.listen(ctx); err != nil && ctx.Err() == nil {
				a.log.Error("listener stopped, starting again", "error", err.Error())
			}
			select {
			case <-time.After(time.Second):
			case <-ctx.Done():
			}
		}
	})
	wg.Wait()
}
