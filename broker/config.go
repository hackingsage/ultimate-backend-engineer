package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"regexp"
	"time"
)

type config struct {
	Addr          string        `json:"addr"`
	DataDir       string        `json:"data_dir"`
	WritePassword string        `json:"write_password"` // or BROKER_WRITE_PASSWORD
	ReadPassword  string        `json:"read_password"`  // or BROKER_READ_PASSWORD
	Topics        []topicConfig `json:"topics"`
}

type topicConfig struct {
	Name       string   `json:"name"`
	Partitions int      `json:"partitions"`
	MaxAge     duration `json:"max_age"`   // older segments are deleted; 7 days if left out
	MaxBytes   int64    `json:"max_bytes"` // per partition; 1 GiB if left out
}

// duration reads "168h" from JSON, and not a number of nanoseconds.
type duration struct{ time.Duration }

func (d *duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	v, err := time.ParseDuration(s)
	d.Duration = v
	return err
}

var safeName = regexp.MustCompile(`^[a-z0-9._-]{1,100}$`) // topic names become folder names; on Windows, A and a are one folder

func loadConfig(path string) (config, error) {
	c := config{Addr: "127.0.0.1:9001", DataDir: "data"}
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
	c.WritePassword = cmp.Or(os.Getenv("BROKER_WRITE_PASSWORD"), c.WritePassword)
	c.ReadPassword = cmp.Or(os.Getenv("BROKER_READ_PASSWORD"), c.ReadPassword)
	if err := c.check(); err != nil {
		return c, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

// ANCHOR: only_here
func (c *config) check() error {
	if (c.WritePassword == "" || c.ReadPassword == "") && !loopback(c.Addr) {
		return errors.New("without both passwords, addr must be on this machine only, like 127.0.0.1:9001")
	}
	// ANCHOR_END: only_here
	if len(c.Topics) == 0 {
		return errors.New("there are no topics")
	}
	seen := map[string]bool{}
	for i := range c.Topics {
		t := &c.Topics[i]
		if !safeName.MatchString(t.Name) || seen[t.Name] {
			return fmt.Errorf("topic %q: every topic needs a name of its own, of small letters, digits, '.', '_' and '-'", t.Name)
		}
		seen[t.Name] = true
		if t.Partitions < 1 || t.Partitions > 256 {
			return fmt.Errorf("topic %s: partitions must be from 1 to 256", t.Name)
		}
		t.MaxAge.Duration = cmp.Or(t.MaxAge.Duration, 7*24*time.Hour)
		t.MaxBytes = cmp.Or(t.MaxBytes, 1<<30)
	}
	return nil
}

// ANCHOR: loopback
func loopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	ip := net.ParseIP(host)
	return err == nil && (host == "localhost" || ip != nil && ip.IsLoopback()) // ":9001" has no host and means everybody
}

// ANCHOR_END: loopback
