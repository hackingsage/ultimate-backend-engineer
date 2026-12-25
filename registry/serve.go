package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"sync"
	"time"
)

// ANCHOR: serve

// serve runs one node until ctx ends or its disk fails.
func serve(ctx context.Context, c config, name string, fs fsys, log *slog.Logger) (err error) {
	self := slices.IndexFunc(c.Nodes, func(n nodeConfig) bool { return n.Name == name })
	if self < 0 {
		return fmt.Errorf("there's no node %q in the configuration", name)
	}
	me := c.Nodes[self]
	log = log.With("node", name)
	clients, err := net.Listen("tcp", me.Client)
	if err != nil {
		return err
	}
	defer clients.Close()
	others, err := net.Listen("tcp", me.Peer)
	if err != nil {
		return err
	}
	defer others.Close()

	d, v, s, entries, err := openDisk(fs, me.Dir)
	if err != nil {
		return err
	}
	defer d.close()
	if d.cut > 0 {
		log.Warn("the last record was damaged, as after a power cut, and is gone", "bytes", d.cut)
	}
	var addrs, names []string
	for _, n := range c.Nodes {
		addrs, names = append(addrs, n.Peer), append(names, n.Name)
	}
	p := newPeers(self, addrs, c.peerPassword, log)
	n, err := newNode(self, names, d, v, s, entries, p, log)
	if err != nil {
		return err
	}

	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	var running sync.WaitGroup
	for to := range c.Nodes {
		if to != self {
			running.Go(func() { p.run(ctx, to) })
		}
	}
	quiet := slog.NewLogLogger(log.Handler(), slog.LevelWarn)
	front := &http.Server{Handler: n.clientRoutes(c), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, MaxHeaderBytes: 16 << 10, ErrorLog: quiet,
		WriteTimeout: longestWait + 15*time.Second,                      // for those who ask and never read the answer
		BaseContext:  func(net.Listener) context.Context { return ctx }} // so that those who wait for news don't hold up the end
	back := &http.Server{Handler: n.peerRoutes(c.peerPassword), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second, ErrorLog: quiet}
	for server, listener := range map[*http.Server]net.Listener{front: clients, back: others} {
		running.Go(func() {
			if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
				stop(err)
			}
		})
	}
	log.Info("listening", "clients", me.Client, "nodes", me.Peer)
	running.Go(func() { stop(n.run(ctx)) })
	<-ctx.Done()
	grace, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	front.Shutdown(grace)
	back.Shutdown(grace)
	running.Wait()
	if err := context.Cause(ctx); !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

// ANCHOR_END: serve
