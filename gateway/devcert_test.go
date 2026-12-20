package main

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestDevCert(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := writeDevCert(dir); err != nil {
		t.Fatal(err)
	}
	certPath, keyPath := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	pair, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		t.Fatal(err)
	}
	if days := time.Until(pair.Leaf.NotAfter).Hours() / 24; days < 29.9 || days > 30.1 {
		t.Errorf("valid for %.2f days", days)
	}
	if pair.Leaf.IsCA {
		t.Error("its key could sign certificates for any name")
	}
	info, err := os.Stat(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("key.pem has mode %v", info.Mode())
	}

	s := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	s.TLS = &tls.Config{Certificates: []tls.Certificate{pair}}
	s.StartTLS()
	defer s.Close()
	certPEM, err := os.ReadFile(certPath)
	if err != nil {
		t.Fatal(err)
	}
	trusting := x509.NewCertPool()
	trusting.AppendCertsFromPEM(certPEM)
	get := func(pool *x509.CertPool, name string) error {
		transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: name}}
		defer transport.CloseIdleConnections()
		resp, err := (&http.Client{Transport: transport}).Get(s.URL)
		if err == nil {
			resp.Body.Close()
		}
		return err
	}
	for _, name := range []string{"localhost", "127.0.0.1", "::1"} {
		if err := get(trusting, name); err != nil {
			t.Errorf("a client that trusts it, for %s: %v", name, err)
		}
	}
	var wrongName x509.HostnameError
	if err := get(trusting, "bank.example"); !errors.As(err, &wrongName) {
		t.Errorf("for another name: %v", err)
	}
	var unknown x509.UnknownAuthorityError
	if err := get(x509.NewCertPool(), "localhost"); !errors.As(err, &unknown) {
		t.Errorf("a client that doesn't trust it: %v", err)
	}
}

func TestDevCertKeepsExistingFiles(t *testing.T) {
	t.Parallel()
	for existing, other := range map[string]string{"cert.pem": "key.pem", "key.pem": "cert.pem"} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, existing), []byte("precious"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := writeDevCert(dir); !errors.Is(err, fs.ErrExist) {
			t.Errorf("%s exists: %v", existing, err)
		}
		if got, _ := os.ReadFile(filepath.Join(dir, existing)); string(got) != "precious" {
			t.Errorf("%s was overwritten", existing)
		}
		if _, err := os.Stat(filepath.Join(dir, other)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s was left there alone: %v", other, err)
		}
	}
}
