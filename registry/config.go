package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
)

type config struct {
	Nodes []nodeConfig `json:"nodes"`

	writePassword, readPassword, peerPassword string // only from the environment
}

type nodeConfig struct {
	Name   string `json:"name"`
	Client string `json:"client"` // where programs ask
	Peer   string `json:"peer"`   // where the other nodes talk to it
	Dir    string `json:"dir"`    // for its files, seen from the folder of the configuration
}

func loadConfig(path string) (config, error) {
	c := config{writePassword: os.Getenv("REGISTRY_WRITE_PASSWORD"), readPassword: os.Getenv("REGISTRY_READ_PASSWORD"),
		peerPassword: os.Getenv("REGISTRY_PEER_PASSWORD")}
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
	if err := c.check(); err != nil {
		return c, fmt.Errorf("%s: %w", path, err)
	}
	for i := range c.Nodes {
		if dir := c.Nodes[i].Dir; !filepath.IsAbs(dir) {
			c.Nodes[i].Dir = filepath.Join(filepath.Dir(path), dir)
		}
	}
	return c, nil
}

func (c config) check() error {
	if len(c.Nodes) != 3 && len(c.Nodes) != 5 {
		return errors.New("there must be 3 or 5 nodes: an even number survives no more failures than one less")
	}
	seen := map[string]bool{}
	for _, n := range c.Nodes {
		if n.Name == "" || n.Dir == "" {
			return errors.New("each node needs a name and a dir")
		}
		for _, value := range []string{"name " + n.Name, "address " + n.Client, "address " + n.Peer, "dir " + n.Dir} {
			if seen[value] {
				return fmt.Errorf("the %s is there twice", value)
			}
			seen[value] = true
		}
		for _, addr := range []string{n.Client, n.Peer} {
			host, port, err := net.SplitHostPort(addr)
			if err != nil || host == "" || port == "" {
				return fmt.Errorf("the address %q must look like 127.0.0.1:8501", addr)
			}
			ip := net.ParseIP(host)
			if local := host == "localhost" || ip != nil && ip.IsLoopback(); !local && (c.writePassword == "" || c.readPassword == "" || c.peerPassword == "") {
				return errors.New("beyond this machine, all three passwords must be set: REGISTRY_WRITE_PASSWORD, REGISTRY_READ_PASSWORD and REGISTRY_PEER_PASSWORD")
			}
		}
	}
	return nil
}
