package main

import (
	"cmp"
	"errors"
	"os"
)

type config struct {
	databaseURL string
	addr        string
}

func loadConfig() (config, error) {
	c := config{
		databaseURL: os.Getenv("DATABASE_URL"),
		addr:        cmp.Or(os.Getenv("ADDR"), "127.0.0.1:8081"),
	}
	if c.databaseURL == "" {
		return c, errors.New("DATABASE_URL is not set")
	}
	return c, nil
}
