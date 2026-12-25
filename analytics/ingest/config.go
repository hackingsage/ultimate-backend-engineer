package main

import (
	"cmp"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
)

type config struct {
	dir      string // ANALYTICS_DIR: where the files are
	broker   string // BROKER_URL
	password string // BROKER_PASSWORD: the one for reading is enough
	topic    string // TOPIC
	metrics  string // METRICS_ADDR: for /healthz and /metrics. Empty: nowhere
}

func loadConfig() (config, error) {
	c := config{dir: os.Getenv("ANALYTICS_DIR"), broker: strings.TrimSuffix(os.Getenv("BROKER_URL"), "/"), password: os.Getenv("BROKER_PASSWORD"),
		topic: cmp.Or(os.Getenv("TOPIC"), "ledger.entries"), metrics: os.Getenv("METRICS_ADDR")}
	if c.dir == "" {
		return c, errors.New("ANALYTICS_DIR must name the folder for the files")
	}
	return c, nil
}

// checkBroker is only for the commands that talk to it.
func (c config) checkBroker() error {
	u, err := url.Parse(c.broker)
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" {
		return fmt.Errorf("BROKER_URL must look like http://127.0.0.1:9001, and not %q", c.broker)
	}
	return nil
}
