package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func tryConfig(t *testing.T, text string) (config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "gateway.json")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return loadConfig(path)
}

func TestConfigDefaults(t *testing.T) {
	c, err := tryConfig(t, `{"routes":[{"prefix":"/v1/","copies":["http://127.0.0.1:8081/"],"total_timeout":"9s"}]}`)
	if err != nil {
		t.Fatal(err)
	}
	r := c.Routes[0]
	if c.Listen != "127.0.0.1:8000" || r.TryTimeout.Duration != 4*time.Second || r.TotalTimeout.Duration != 9*time.Second ||
		r.MaxInFlight != 100 || c.Limits.Login != (rate{10, 10}) {
		t.Errorf("%+v", c)
	}
}

func TestConfigRefuses(t *testing.T) {
	const route = `"routes":[{"prefix":"/v1/","copies":["http://127.0.0.1:8081"]}]`
	for text, want := range map[string]string{
		`{"listen":"0.0.0.0:8000",` + route + `}`:        "without a certificate",
		`{"listen":":8000",` + route + `}`:               "without a certificate",
		`{"listen":"192.168.1.5:80",` + route + `}`:      "without a certificate",
		`{"admin":"0.0.0.0:8001",` + route + `}`:         "admin",
		`{"cert":"cert.pem",` + route + `}`:              "belong together",
		`{"limit":{},` + route + `}`:                     "unknown field",
		`{"limits":{"login":{"burst":0}},` + route + `}`: "limits need",
		`{}`: "no routes",
		`{"routes":[{"prefix":"v1","copies":["http://a"]}]}`:                                           "slash",
		`{"routes":[{"prefix":"/v1/","copies":[]}]}`:                                                   "needs copies",
		`{"routes":[{"prefix":"/v1/","copies":["127.0.0.1:8081"]}]}`:                                   "must look like",
		`{"routes":[{"prefix":"/v1/","copies":["http://a/path"]}]}`:                                    "must look like",
		`{"routes":[{"prefix":"/v1/","copies":["http://a"],"try_timeout":"5s","total_timeout":"4s"}]}`: "isn't shorter",
	} {
		if _, err := tryConfig(t, text); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", text, err, want)
		}
	}
	if _, err := tryConfig(t, `{"listen":"0.0.0.0:443","cert":"c","key":"k",`+route+`}`); err != nil {
		t.Errorf("with a certificate: %v", err)
	}
}
