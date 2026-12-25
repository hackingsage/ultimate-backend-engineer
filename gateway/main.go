// Command gateway stands between clients and several copies of a service.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "gateway:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	switch {
	case len(args) == 2 && args[0] == "serve":
		c, err := loadConfig(args[1])
		if err != nil {
			return err
		}
		return serve(ctx, c, slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	case len(args) == 1 && args[0] == "dev-cert":
		return writeDevCert(".")
	}
	return errors.New("usage: gateway serve <config.json> | dev-cert")
}

// ANCHOR: serve
// serve runs the public server, the private one, the health checks and the questions to the registry until ctx ends.
func serve(ctx context.Context, c config, log *slog.Logger) error {
	g, err := newGateway(c, log)
	if err != nil {
		return err
	}
	public, err := net.Listen("tcp", c.Listen)
	if err != nil {
		return err
	}
	defer public.Close()
	private, err := net.Listen("tcp", c.Admin)
	if err != nil {
		return err
	}
	defer private.Close()

	longest := time.Duration(0)
	for _, r := range c.Routes {
		longest = max(longest, r.TotalTimeout.Duration)
	}
	front := &http.Server{
		Handler:           g,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      longest + 10*time.Second, // reading the body comes before the total timeout begins
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    32 << 10,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}
	if c.Cert != "" {
		pair, err := tls.LoadX509KeyPair(c.Cert, c.Key)
		if err != nil {
			return err
		}
		front.TLSConfig = &tls.Config{Certificates: []tls.Certificate{pair}}
	}
	back := &http.Server{Handler: g.admin(), ReadHeaderTimeout: 5 * time.Second}

	background, stop := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer stop()
	checker := &http.Client{Transport: newForwarder(connectTimeout).transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }} // a redirect isn't "ready"
	for _, rt := range g.routes {
		wg.Go(func() { rt.pool.watch(background, checker, time.Second, 500*time.Millisecond, "/readyz", log) })
		if rt.cfg.Service != "" {
			wg.Go(func() { newFollower(rt.cfg.Service, *c.Registry, checker, rt.pool, log).follow(background) })
		}
	}
	failed := make(chan error, 2)
	go func() {
		if c.Cert != "" {
			failed <- front.ServeTLS(public, "", "")
		} else {
			failed <- front.Serve(public)
		}
	}()
	go func() { failed <- back.Serve(private) }()
	log.Info("listening", "addr", public.Addr().String(), "admin", private.Addr().String(), "tls", c.Cert != "")
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	grace, cancel := context.WithTimeout(context.Background(), longest+3*time.Second)
	defer cancel()
	return errors.Join(front.Shutdown(grace), back.Shutdown(grace))
}

// ANCHOR_END: serve

func (g *gateway) admin() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok\n") })
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		for _, rt := range g.routes {
			usable := false
			for _, s := range rt.pool.states() {
				usable = usable || s.State == "ok" || s.State == "trial"
			}
			if !usable {
				http.Error(w, "no copy of "+rt.cfg.Prefix+" is usable", http.StatusServiceUnavailable)
				return
			}
		}
		io.WriteString(w, "ok\n")
	})
	mux.HandleFunc("GET /metrics", g.serveMetrics)
	return mux
}
