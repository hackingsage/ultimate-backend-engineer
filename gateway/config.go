package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
)

// ANCHOR: config
type config struct {
	Listen string        `json:"listen"`
	Admin  string        `json:"admin"` // health and metrics: not for the public
	Cert   string        `json:"cert"`  // with a certificate and a key we speak HTTPS
	Key    string        `json:"key"`
	Routes []routeConfig `json:"routes"`
	Limits limitsConfig  `json:"limits"`
	Cache  *cacheConfig  `json:"cache"` // optional: with it, several gateways share the limits

	Registry *registryConfig `json:"registry"` // optional: it knows the copies of each route that names a service
}

type routeConfig struct {
	Prefix       string   `json:"prefix"`
	Copies       []string `json:"copies"`
	Service      string   `json:"service"`       // its name in the registry; then copies are only the start
	TryTimeout   duration `json:"try_timeout"`   // for one try of a request that may be repeated
	TotalTimeout duration `json:"total_timeout"` // for everything together
	MaxInFlight  int      `json:"max_in_flight"` // per copy
	LoginPaths   []string `json:"login_paths"`   // "POST /v1/sessions": these get the strict limit too
}

type limitsConfig struct {
	Address rate `json:"address"` // every request, by client address
	Login   rate `json:"login"`   // login paths, by client address
	Token   rate `json:"token"`   // requests with a token, by token
}

type cacheConfig struct {
	Addresses []string `json:"addresses"`
	Password  string   `json:"password"` // or in the environment, as CACHE_PASSWORD, which wins
}

type registryConfig struct {
	Addresses []string `json:"addresses"`
	Password  string   `json:"-"` // only from the environment, as REGISTRY_READ_PASSWORD
}

type rate struct {
	PerMinute float64 `json:"per_minute"`
	Burst     int     `json:"burst"`
}

// ANCHOR_END: config

type duration struct{ time.Duration }

func (d *duration) UnmarshalJSON(raw []byte) (err error) {
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return err
	}
	d.Duration, err = time.ParseDuration(text)
	return err
}

func loadConfig(path string) (config, error) {
	c := config{Listen: "127.0.0.1:8000", Admin: "127.0.0.1:8001", Limits: limitsConfig{
		Address: rate{6000, 200}, Login: rate{10, 10}, Token: rate{3000, 100}}}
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
	if password := os.Getenv("CACHE_PASSWORD"); c.Cache != nil && password != "" {
		c.Cache.Password = password
	}
	if c.Registry != nil {
		c.Registry.Password = os.Getenv("REGISTRY_READ_PASSWORD")
	}
	if err := c.check(); err != nil {
		return c, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

func (c *config) check() error {
	if (c.Cert == "") != (c.Key == "") {
		return errors.New("cert and key belong together")
	}
	if c.Cert == "" && !loopback(c.Listen) {
		return fmt.Errorf("without a certificate, listen must be an address of this machine only, like 127.0.0.1:8000, and not %q", c.Listen)
	}
	if !loopback(c.Admin) { // it has no password
		return fmt.Errorf("admin must be an address of this machine only, like 127.0.0.1:8001, and not %q", c.Admin)
	}
	for _, r := range []rate{c.Limits.Address, c.Limits.Login, c.Limits.Token} {
		if r.PerMinute <= 0 || r.Burst < 1 {
			return errors.New("limits need a positive per_minute and a burst of at least 1")
		}
	}
	if c.Cache != nil {
		if len(c.Cache.Addresses) == 0 {
			return errors.New("the cache needs addresses")
		}
		for _, address := range c.Cache.Addresses {
			if host, _, err := net.SplitHostPort(address); err != nil || host == "" {
				return fmt.Errorf("the address %q of the cache must look like 127.0.0.1:7001", address)
			}
		}
	}
	if c.Registry != nil {
		if len(c.Registry.Addresses) == 0 {
			return errors.New("the registry needs addresses")
		}
		for _, address := range c.Registry.Addresses {
			if host, _, err := net.SplitHostPort(address); err != nil || host == "" {
				return fmt.Errorf("the address %q of the registry must look like 127.0.0.1:8501", address)
			}
		}
	}
	if len(c.Routes) == 0 {
		return errors.New("there are no routes")
	}
	for i := range c.Routes {
		r := &c.Routes[i]
		if r.TryTimeout.Duration == 0 {
			r.TryTimeout.Duration = 4 * time.Second
		}
		if r.TotalTimeout.Duration == 0 {
			r.TotalTimeout.Duration = 12 * time.Second
		}
		if r.MaxInFlight == 0 {
			r.MaxInFlight = 100
		}
		if !strings.HasPrefix(r.Prefix, "/") || !strings.HasSuffix(r.Prefix, "/") {
			return fmt.Errorf("the prefix %q must begin and end with a slash", r.Prefix)
		}
		if r.TryTimeout.Duration < 0 || r.TotalTimeout.Duration < r.TryTimeout.Duration || r.MaxInFlight < 0 || len(r.Copies) == 0 && r.Service == "" {
			return fmt.Errorf("route %s needs copies or a service, and a total_timeout that isn't shorter than try_timeout", r.Prefix)
		}
		if r.Service != "" && (c.Registry == nil || !goodService.MatchString(r.Service)) {
			return fmt.Errorf("the service %q needs a registry, and a name of a-z, 0-9 and -", r.Service)
		}
		if _, err := r.urls(); err != nil {
			return err
		}
	}
	return nil
}

var goodService = regexp.MustCompile(`^[a-z0-9-]{1,63}$`)

func (r routeConfig) urls() (urls []*url.URL, err error) {
	for _, s := range r.Copies {
		u, err := copyURL(s)
		if err != nil {
			return nil, err
		}
		urls = append(urls, u)
	}
	return urls, nil
}

// copyURL checks the address of a copy, whether it comes from the file or from the registry.
func copyURL(s string) (*url.URL, error) {
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" || strings.Trim(u.Path, "/") != "" || u.RawQuery != "" || u.User != nil {
		return nil, fmt.Errorf("the copy %q must look like http://127.0.0.1:8081", s)
	}
	u.Path = ""
	return u, nil
}

func loopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	ip := net.ParseIP(host)
	return err == nil && (host == "localhost" || ip != nil && ip.IsLoopback()) // ":8000" has no host and means everybody
}
