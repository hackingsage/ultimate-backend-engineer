package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"net"
	"os"
	"path/filepath"
	"time"
)

// ANCHOR: dev_cert

// writeDevCert writes cert.pem and key.pem, for trying out TLS on this machine. Nobody has checked who we are: the certificate
// is signed with its own key, so a client believes it only after being told to.
func writeDevCert(dir string) error {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	now := time.Now()
	cert := &x509.Certificate{
		Subject:               pkix.Name{CommonName: "gateway dev-cert"},
		DNSNames:              []string{"localhost"}, // clients look here, and not at the CommonName
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback},
		NotBefore:             now,
		NotAfter:              now.AddDate(0, 0, 30),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true, // and IsCA is false: whoever steals the key can't sign certificates for other names
	}
	certDER, err := x509.CreateCertificate(rand.Reader, cert, cert, &key.PublicKey, key)
	if err != nil {
		return err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return err
	}
	certPath, keyPath := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	if err := writeNew(certPath, 0o644, "CERTIFICATE", certDER); err != nil {
		return err
	}
	if err := writeNew(keyPath, 0o600, "PRIVATE KEY", keyDER); err != nil {
		os.Remove(certPath) // ours, from a moment ago, and useless without its key
		return err
	}
	return nil
}

// ANCHOR_END: dev_cert

// writeNew fails if the file exists. Windows ignores mode: there, the folder decides who can read the file.
func writeNew(path string, mode os.FileMode, kind string, der []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	err = pem.Encode(f, &pem.Block{Type: kind, Bytes: der})
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return err
}
