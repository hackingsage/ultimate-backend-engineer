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
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "api:", err)
		os.Exit(1)
	}
}

const usage = "usage: api serve | migrate | create-admin <email> | reconcile | events resend --since <RFC 3339 time>"

func run(ctx context.Context, args []string) error {
	if len(args) == 0 {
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

	switch args[0] {
	case "serve":
		log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
		ln, err := net.Listen("tcp", cfg.addr)
		if err != nil {
			return err
		}
		log.Info("listening", "addr", ln.Addr().String())
		a := newApp(pool, log)
		if len(cfg.cacheAddrs) > 0 {
			a.rememberTokens(newCache(cfg.cacheAddrs, cfg.cachePassword, log), cfg.cacheKey)
		}
		if cfg.brokerURL != "" {
			a.events = newSender(pool, cfg.brokerURL, cfg.brokerPassword, log)
			go a.events.run(ctx)
		}
		return serve(ctx, ln, a.routes())
	case "migrate":
		return migrate(ctx, pool)
	case "create-admin":
		if len(args) != 2 {
			return errors.New(usage)
		}
		fmt.Fprint(os.Stderr, "password (it will be visible): ")
		return createAdmin(ctx, newApp(pool, slog.Default()), args[1], os.Stdin)
	case "reconcile":
		wrong, err := reconcile(ctx, pool)
		for _, line := range wrong {
			fmt.Println(line)
		}
		if err == nil && len(wrong) > 0 {
			err = fmt.Errorf("the books don't balance: %d problems", len(wrong))
		} else if err == nil {
			fmt.Println("the books balance")
		}
		return err
	case "events":
		if len(args) != 4 || args[1] != "resend" || args[2] != "--since" {
			return errors.New(usage)
		}
		since, err := time.Parse(time.RFC3339, args[3])
		if err != nil {
			return err
		}
		added, err := resend(ctx, pool, since)
		fmt.Printf("%d entries added to the outbox\n", added)
		return err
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
