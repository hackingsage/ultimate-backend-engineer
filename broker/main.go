package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "broker:", err)
		os.Exit(1)
	}
}

const usage = `usage:
  broker serve <config.json>
  broker cli produce <url> <topic> <key> <json value>
  broker cli read <url> <topic> <partition> <offset>
The cli takes its password from BROKER_PASSWORD.`

func run(ctx context.Context, args []string, out io.Writer) error {
	switch {
	case len(args) == 2 && args[0] == "serve":
		c, err := loadConfig(args[1])
		if err != nil {
			return err
		}
		log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
		b, err := newBroker(c, osFS{}, log)
		if err != nil {
			return err
		}
		defer b.close()
		ln, err := net.Listen("tcp", c.Addr)
		if err != nil {
			return err
		}
		log.Info("listening", "addr", ln.Addr().String())
		return b.serve(ctx, ln)
	case len(args) == 6 && args[0] == "cli" && args[1] == "produce":
		if !json.Valid([]byte(args[5])) {
			return fmt.Errorf("the value isn't JSON: %s", args[5])
		}
		body, _ := json.Marshal(map[string]any{"events": []event{{Key: args[4], Value: json.RawMessage(args[5])}}})
		return call(ctx, "POST", args[2]+"/topics/"+args[3]+"/events", body, out)
	case len(args) == 6 && args[0] == "cli" && args[1] == "read":
		return call(ctx, "GET", fmt.Sprintf("%s/topics/%s/partitions/%s/events?offset=%s", args[2], args[3], args[4], args[5]), nil, out)
	}
	return errors.New(usage)
}

// call sends one request and prints the answer.
func call(ctx context.Context, method, url string, body []byte, out io.Writer) error {
	ctx, stop := context.WithTimeout(ctx, 30*time.Second)
	defer stop()
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(url, "/"), bytes.NewReader(body))
	if err != nil {
		return err
	}
	if p := os.Getenv("BROKER_PASSWORD"); p != "" {
		req.Header.Set("Authorization", "Bearer "+p)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(resp.Body)
	fmt.Fprint(out, string(answer))
	if err == nil && resp.StatusCode != http.StatusOK {
		err = fmt.Errorf("%s", resp.Status)
	}
	return err
}
