// The registry: a list of who is where, kept by three nodes that agree.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
)

const usage = `usage:
  registry serve <config> <node>      one node
  ` + runUsage + `
                                      start a program and keep it on the list
  registry find <service> [--one]     print the URLs of its copies, or a single one
  registry forget <service> <id>      take a copy off the list
  registry status                     the nodes and the services

All but serve find the nodes with REGISTRY_ADDRESSES. Without it: ` + devAddresses + `
Passwords: REGISTRY_WRITE_PASSWORD (run, forget), REGISTRY_READ_PASSWORD (find, status)`

// exited is how the program ended that we ran. We end with the same code.
type exited int

func (e exited) Error() string { return fmt.Sprintf("the program ended with code %d", int(e)) }

func main() {
	err := command(os.Args[1:], os.Stdout)
	var code exited
	if errors.As(err, &code) {
		os.Exit(int(code))
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "registry:", err)
		os.Exit(1)
	}
}

func command(args []string, out io.Writer) error {
	ctx := context.Background()
	what := ""
	if len(args) > 0 {
		what, args = args[0], args[1:]
	}
	switch {
	case what == "serve" && len(args) == 2:
		c, err := loadConfig(args[0])
		if err != nil {
			return err
		}
		ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM) // only here: run has its own way with signals
		defer stop()
		return serve(ctx, c, args[1], osFS{}, slog.New(slog.NewTextHandler(os.Stderr, nil)))
	case what == "run":
		s, err := parseRun(args)
		if err != nil {
			return err
		}
		code, err := runProgram(s)
		if err != nil {
			return err
		}
		return exited(code)
	case what == "find" && len(args) == 1 && args[0] != "--one":
		return find(ctx, out, args[0], false)
	case what == "find" && len(args) == 2 && args[0] == "--one":
		return find(ctx, out, args[1], true)
	case what == "find" && len(args) == 2 && args[1] == "--one":
		return find(ctx, out, args[0], true)
	case what == "forget" && len(args) == 2:
		return forget(ctx, out, args[0], args[1])
	case what == "status" && len(args) == 0:
		return showStatus(ctx, out)
	}
	return fmt.Errorf("unknown command\n%s", usage)
}
