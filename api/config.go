package main

import (
	"cmp"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
)

type config struct {
	databaseURL string
	addr        string
	// Empty: no cache. All ledgers over one database must agree about this. One without the cache tells nobody when a user
	// logs out, and the others may believe a remembered answer for 5 more seconds.
	cacheAddrs    []string
	cachePassword string
	cacheKey      string
}

func loadConfig() (config, error) {
	c := config{
		databaseURL: os.Getenv("DATABASE_URL"),
		addr:        cmp.Or(os.Getenv("ADDR"), "127.0.0.1:8081"),
	}
	if c.databaseURL == "" {
		return c, errors.New("DATABASE_URL is not set")
	}
	if list := os.Getenv("CACHE_ADDRS"); list != "" {
		c.cachePassword, c.cacheKey = os.Getenv("CACHE_PASSWORD"), os.Getenv("CACHE_KEY")
		for _, addr := range strings.Split(list, ",") {
			addr = strings.TrimSpace(addr)
			if host, _, err := net.SplitHostPort(addr); err != nil || host == "" {
				return c, fmt.Errorf("the address %q in CACHE_ADDRS must look like 127.0.0.1:7001", addr)
			}
			c.cacheAddrs = append(c.cacheAddrs, addr)
		}
		if len(c.cacheKey) < 32 {
			return c, errors.New("CACHE_ADDRS needs a CACHE_KEY of at least 32 characters, the same one for all ledgers")
		}
	}
	return c, nil
}
