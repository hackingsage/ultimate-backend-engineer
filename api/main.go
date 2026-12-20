// Command api is the ledger API: accounts and money transfers over HTTP, stored in Postgres.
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

	"github.com/jackc/pgx/v5/pgxpool"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "api:", err)
		os.Exit(1)
	}
}

const usage = "usage: api serve | migrate"

func run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	pool, err := pgxpool.New(ctx, cfg.databaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()

	switch args[0] {
	case "serve":
		log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
		ln, err := net.Listen("tcp", cfg.addr)
		if err != nil {
			return err
		}
		log.Info("listening", "addr", ln.Addr().String())
		return serve(ctx, ln, newApp(pool, log).routes())
	case "migrate":
		return migrate(ctx, pool)
	default:
		return errors.New(usage)
	}
}

// ANCHOR: serve
// serve answers requests until ctx ends, then lets the ones in progress finish.
func serve(ctx context.Context, ln net.Listener, h http.Handler) error {
	srv := &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second, // longer than requestTimeout, so we can still send the 503
		IdleTimeout:       60 * time.Second,
	}
	failed := make(chan error, 1)
	go func() { failed <- srv.Serve(ln) }()
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	// ctx has already ended, so the grace period needs a context of its own.
	grace, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return srv.Shutdown(grace)
}

// ANCHOR_END: serve
