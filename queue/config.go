package main

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"time"
)

// config is what `queue serve` needs to know.
type config struct {
	databaseURL   string
	addr          string
	producerToken string // may add jobs and look at them
	workerToken   string // may take jobs and report on them
	lease         time.Duration
}

func loadConfig() (config, error) {
	c := config{
		databaseURL:   os.Getenv("DATABASE_URL"),
		addr:          cmp.Or(os.Getenv("ADDR"), "127.0.0.1:8082"),
		producerToken: os.Getenv("PRODUCER_TOKEN"),
		workerToken:   os.Getenv("WORKER_TOKEN"),
	}
	var err error
	if c.lease, err = time.ParseDuration(cmp.Or(os.Getenv("LEASE"), "30s")); err != nil || c.lease < time.Second {
		return c, fmt.Errorf("LEASE must be at least 1s, like 30s")
	}
	if c.databaseURL == "" {
		return c, errors.New("DATABASE_URL is not set")
	}
	return c, nil
}

// checkTokens is for `serve` only: `migrate` doesn't need them.
func (c config) checkTokens() error {
	if len(c.producerToken) < 16 || len(c.workerToken) < 16 || c.producerToken == c.workerToken {
		return errors.New("PRODUCER_TOKEN and WORKER_TOKEN must be different, and at least 16 characters each")
	}
	return nil
}
