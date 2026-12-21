package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
)

type config struct {
	Nodes    []nodeConfig `json:"nodes"`     // the same list in the same order for every node
	Password string       `json:"password"`  // or CACHE_PASSWORD
	MaxBytes int64        `json:"max_bytes"` // per shard; a node holds two shards
	DataDir  string       `json:"data_dir"`  // where a node remembers its votes
}

type nodeConfig struct {
	Name   string `json:"name"`
	Client string `json:"client"` // where clients connect
	Peer   string `json:"peer"`   // where the other nodes connect
}

func loadConfig(path string) (config, error) {
	c := config{MaxBytes: 256 << 20, DataDir: "."}
	f, err := os.Open(path)
	if err != nil {
		return c, err
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return c, fmt.Errorf("%s: %w", path, err)
	}
	c.Password = cmp.Or(os.Getenv("CACHE_PASSWORD"), c.Password)
	if err := c.check(); err != nil {
		return c, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

func (c *config) check() error {
	if len(c.Nodes) != 1 && len(c.Nodes) < 3 {
		return errors.New("use one node, or at least three: with two, neither has a majority when the other one is gone")
	}
	if c.MaxBytes < 1<<20 {
		return errors.New("max_bytes must be at least 1048576")
	}
	seen := map[string]bool{}
	for _, n := range c.Nodes {
		if n.Name == "" || seen[n.Name] {
			return errors.New("every node needs a name of its own")
		}
		seen[n.Name] = true
		if c.Password == "" && (!loopback(n.Client) || !loopback(n.Peer)) {
			return fmt.Errorf("without a password, node %s must use addresses of this machine only, like 127.0.0.1:7001", n.Name)
		}
	}
	return nil
}

// self finds a node by its name.
func (c *config) self(name string) (int, error) {
	for i, n := range c.Nodes {
		if n.Name == name {
			return i, nil
		}
	}
	return 0, fmt.Errorf("there is no node %q in the configuration", name)
}

func loopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	ip := net.ParseIP(host)
	return err == nil && (host == "localhost" || ip != nil && ip.IsLoopback()) // ":7001" has no host and means everybody
}
