// Command ingest reads the ledger's events from the broker and writes them into column files.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "ingest:", err)
		os.Exit(1)
	}
}

const usage = `usage:
  ingest            reads the broker and writes files, until it's stopped
  ingest check      reads every file and reports damage
  ingest repaired   what was lost has been sent again (api events resend) and the ledger's outbox is empty: forget the losses
                    once everything that the broker has now is saved
  ingest restart    it's another broker: read it from its oldest event. Only while ingest isn't running`

func run(ctx context.Context, args []string, out io.Writer) error {
	command := ""
	if len(args) == 1 {
		command = args[0]
	}
	if len(args) > 1 || len(args) == 1 && command != "check" && command != "repaired" && command != "restart" {
		return errors.New(usage)
	}
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	switch command {
	case "check":
		return check(osFS{}, cfg.dir, out)
	case "repaired":
		if err := writeSynced(osFS{}, filepath.Join(cfg.dir, "repaired"), nil); err != nil {
			return err
		}
		fmt.Fprintln(out, "asked. The running ingest accepts it within seconds, or the next one that runs")
		return nil
	}
	if err := cfg.checkBroker(); err != nil {
		return err
	}
	if command == "restart" {
		return restart(ctx, cfg, osFS{})
	}

	log := slog.New(slog.NewJSONHandler(out, nil))
	st, err := openStore(osFS{}, cfg.dir)
	if err != nil {
		return err
	}
	defer st.close()
	f, err := newFollower(cfg, osFS{}, st, log)
	if err != nil {
		return err
	}
	if cfg.metrics != "" {
		ln, err := net.Listen("tcp", cfg.metrics)
		if err != nil {
			return err
		}
		srv := &http.Server{Handler: f.handler(), ReadTimeout: 5 * time.Second, WriteTimeout: 10 * time.Second}
		go srv.Serve(ln)
		defer srv.Close()
		log.Info("listening", "addr", ln.Addr().String())
	}
	return f.run(ctx)
}

func (f *follower) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { fmt.Fprintln(w, "ok") })
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) {
		m := f.st.now()
		rows, holes := 0, int64(0)
		for _, info := range m.Files {
			rows += info.Rows
		}
		for _, h := range m.Holes {
			holes += h.Count
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		fmt.Fprintf(w, "ingest_events_total %d\ningest_repeats_total %d\ningest_late_events %d\n", f.counted.Load(), f.repeats.Load(), m.Late)
		fmt.Fprintf(w, "ingest_manifest_version %d\ningest_files %d\ningest_rows %d\n", m.Version, len(m.Files), rows)
		fmt.Fprintf(w, "ingest_holes %d\ningest_losses %d\ningest_partitions_away %d\n", holes, len(m.Losses), f.away.Load())
		fmt.Fprintf(w, "ingest_complete_until_seconds %.6f\n", float64(f.complete.Load())/1e6)
		for p, at := range m.Partitions {
			fmt.Fprintf(w, "ingest_partition_next_offset{partition=\"%d\"} %d\n", p, at.Next)
		}
	})
	return mux
}
