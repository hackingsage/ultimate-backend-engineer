// Command cache is a fast shared memory, spread over several nodes, that speaks Redis's protocol.
package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "cache:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	switch {
	case len(args) == 3 && args[0] == "serve":
		c, err := loadConfig(args[1])
		if err != nil {
			return err
		}
		self, err := c.self(args[2])
		if err != nil {
			return err
		}
		log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
		n, err := newNode(c, self, log)
		if err != nil {
			return err
		}
		if err := n.listen(); err != nil {
			return err
		}
		log.Info("listening", "node", args[2], "clients", n.client.Addr().String(), "peers", n.peerplane.Addr().String())
		n.run(ctx)
		return nil
	case len(args) >= 2 && args[0] == "cli":
		return cli(args[1], args[2:], os.Stdin, os.Stdout)
	}
	return errors.New("usage: cache serve <config.json> <node> | cli <address> [command ...]")
}

func randomFloat() float64 { return rand.Float64() }

// cli sends one command, or everything that's typed. The password comes from CACHE_PASSWORD.
func cli(addr string, words []string, in io.Reader, out io.Writer) error {
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	c := &passage{Conn: conn, r: bufio.NewReader(conn), w: bufio.NewWriter(conn)}
	ask := func(words []string) error {
		args := make([][]byte, len(words))
		for i, word := range words {
			args[i] = []byte(word)
		}
		answer, err := c.ask(args...)
		if err == nil {
			fmt.Fprintln(out, show(answer))
		}
		return err
	}
	if password := os.Getenv("CACHE_PASSWORD"); password != "" {
		if answer, err := c.ask([]byte("AUTH"), []byte(password)); err != nil || answer != "OK" {
			return fmt.Errorf("%v %v", answer, err)
		}
	}
	if len(words) > 0 {
		return ask(words)
	}
	for lines := bufio.NewScanner(in); lines.Scan(); {
		if words := strings.Fields(lines.Text()); len(words) > 0 { // no quotes: a word can't contain a space
			if err := ask(words); err != nil {
				return err
			}
		}
	}
	return nil
}

func show(answer any) string {
	switch v := answer.(type) {
	case nil:
		return "(nothing)"
	case respError:
		return "(error) " + string(v)
	case []byte:
		return string(v)
	case []any:
		var b strings.Builder
		for i, item := range v {
			fmt.Fprintf(&b, "%d) %s\n", i+1, show(item))
		}
		return strings.TrimSuffix(b.String(), "\n")
	}
	return fmt.Sprint(answer)
}
