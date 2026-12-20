// Command queue is a job queue: `queue serve` keeps the jobs and hands them out over HTTP, `queue work` does them.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"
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
	return errors.New(usage)
}
