// Command queue is a job queue: `queue serve` keeps the jobs and hands them out over HTTP, `queue work` does them.
package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "queue:", err)
		os.Exit(1)
	}
}

const usage = "usage: queue serve | migrate | work"

func run(ctx context.Context, args []string) error {
	if len(args) != 1 {
		return errors.New(usage)
	}
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	switch args[0] {
	case "work":
		return work(ctx, log)
	case "serve", "migrate":
	default:
		return errors.New(usage)
	}
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	pool, err := connect(ctx, cfg.databaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	if args[0] == "migrate" {
		return migrate(ctx, pool)
	}
	if err := cfg.checkTokens(); err != nil {
		return err
	}
	ln, err := net.Listen("tcp", cfg.addr)
	if err != nil {
		return err
	}
	log.Info("listening", "addr", ln.Addr().String())
	return newApp(pool, log, cfg).serve(ctx, ln)
}

// ANCHOR: serve
// serve answers requests and runs the background loops until ctx ends, then lets requests in progress finish.
func (a *App) serve(ctx context.Context, ln net.Listener) error {
	background, stop := context.WithCancel(ctx)
	stopped := make(chan struct{})
	go func() { a.runBackground(background); close(stopped) }()
	defer func() { stop(); <-stopped }()

	srv := &http.Server{
		Handler:           a.routes(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      requestTimeout + 5*time.Second, // so we can still send the 503
		IdleTimeout:       60 * time.Second,
	}
	failed := make(chan error, 1)
	go func() { failed <- srv.Serve(ln) }()
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	close(a.closing) // workers that wait for a job get an empty answer now, instead of holding us up
	grace, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return srv.Shutdown(grace)
}

// ANCHOR_END: serve

// work runs a worker. It needs no database: the queue's address and a token are enough.
func work(ctx context.Context, log *slog.Logger) error {
	slots, err := strconv.Atoi(cmp.Or(os.Getenv("SLOTS"), "8"))
	if err != nil || slots < 1 || slots > 1000 {
		return errors.New("SLOTS must be 1 to 1000")
	}
	token, key := os.Getenv("WORKER_TOKEN"), os.Getenv("LEDGER_KEY")
	if token == "" || key == "" {
		return errors.New("set WORKER_TOKEN, and LEDGER_KEY to a ledger API key that can write")
	}
	host, _ := os.Hostname()
	w := &worker{
		client:   newClient(cmp.Or(os.Getenv("QUEUE_URL"), "http://127.0.0.1:8082"), token),
		queue:    cmp.Or(os.Getenv("QUEUE"), "ledger"),
		name:     fmt.Sprintf("%.80s-%d", host, os.Getpid()),
		slots:    slots,
		handlers: ledgerHandlers(cmp.Or(os.Getenv("LEDGER_URL"), "http://127.0.0.1:8081"), key, os.Getenv("LEDGER_ADMIN_KEY")),
		log:      log,
	}
	log.Info("working", "queue", w.queue, "name", w.name, "slots", slots)
	return w.run(ctx)
}
