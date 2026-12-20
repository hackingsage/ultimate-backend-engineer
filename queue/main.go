// Command queue is a job queue: `queue serve` keeps the jobs and hands them out over HTTP, `queue work` does them.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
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
