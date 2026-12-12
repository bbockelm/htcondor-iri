package config

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeKeyPair writes a self-signed certificate for host and its key into
// dir, and returns their paths.
func writeKeyPair(t *testing.T, dir, host string) (certPath, keyPath string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: host},
		DNSNames:     []string{host},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kder, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPath, keyPath = filepath.Join(dir, host+".crt"), filepath.Join(dir, host+".key")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kder}), 0o600); err != nil {
		t.Fatal(err)
	}
	return certPath, keyPath
}

func TestTLSKeyPair(t *testing.T) {
	dir := t.TempDir()
	hostCert, hostKey := writeKeyPair(t, dir, "iri.example.org")
	ownCert, ownKey := writeKeyPair(t, dir, "own.example.org")
	missingCert, missingKey := filepath.Join(dir, "none.crt"), filepath.Join(dir, "none.key")
	// HTCondor's knobs as the host sets them: lists, the first pair absent.
	condor := []string{"AUTH_SSL_SERVER_CERTFILE", missingCert + "," + hostCert, "AUTH_SSL_SERVER_KEYFILE", missingKey + ", " + hostKey}
	base := with(minimal(), "IRI_PUBLIC_URL", "https://iri.example.org")

	cases := []struct {
		name             string
		p                params
		cert, key, from  string
		problem, warning string
	}{
		{name: "no certificate anywhere", p: base},
		{name: "HTCondor's host certificate", p: with(base, condor...),
			cert: hostCert, key: hostKey, from: "AUTH_SSL_SERVER_CERTFILE/AUTH_SSL_SERVER_KEYFILE"},
		{name: "of two readable pairs, the last, as HTCondor presents",
			p:    with(base, "AUTH_SSL_SERVER_CERTFILE", ownCert+","+hostCert, "AUTH_SSL_SERVER_KEYFILE", ownKey+","+hostKey),
			cert: hostCert, key: hostKey, from: "AUTH_SSL_SERVER_CERTFILE/AUTH_SSL_SERVER_KEYFILE"},
		{name: "the last readable pair, not the last pair",
			p:    with(base, "AUTH_SSL_SERVER_CERTFILE", hostCert+","+missingCert, "AUTH_SSL_SERVER_KEYFILE", hostKey+","+missingKey),
			cert: hostCert, key: hostKey, from: "AUTH_SSL_SERVER_CERTFILE/AUTH_SSL_SERVER_KEYFILE"},
		{name: "IRI_TLS_* override HTCondor's", p: with(with(base, condor...), "IRI_TLS_CERTIFICATE_FILE", ownCert, "IRI_TLS_KEY_FILE", ownKey),
			cert: ownCert, key: ownKey, from: "IRI_TLS_CERTIFICATE_FILE/IRI_TLS_KEY_FILE",
			warning: "names own.example.org, not iri.example.org"},
		{name: "IRI_TLS_* set to nothing turn TLS off", p: with(with(base, condor...), "IRI_TLS_CERTIFICATE_FILE", "", "IRI_TLS_KEY_FILE", "")},
		{name: "no readable HTCondor pair", p: with(base, "AUTH_SSL_SERVER_CERTFILE", missingCert, "AUTH_SSL_SERVER_KEYFILE", missingKey),
			from: "AUTH_SSL_SERVER_CERTFILE/AUTH_SSL_SERVER_KEYFILE", problem: "AUTH_SSL_SERVER_CERTFILE/AUTH_SSL_SERVER_KEYFILE: no key pair is readable (" + missingCert},
		{name: "a readable certificate without its key", p: with(base, "IRI_TLS_CERTIFICATE_FILE", hostCert, "IRI_TLS_KEY_FILE", missingKey),
			from: "IRI_TLS_CERTIFICATE_FILE/IRI_TLS_KEY_FILE", problem: "IRI_TLS_CERTIFICATE_FILE/IRI_TLS_KEY_FILE: no key pair is readable (" + missingKey},
		{name: "lists of different lengths pair up to the shorter",
			p:    with(base, "IRI_TLS_CERTIFICATE_FILE", hostCert+","+ownCert, "IRI_TLS_KEY_FILE", hostKey),
			cert: hostCert, key: hostKey, from: "IRI_TLS_CERTIFICATE_FILE/IRI_TLS_KEY_FILE"},
	}
	for _, tc := range cases {
		c, err := FromParams(tc.p)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if c.TLSCertFile != tc.cert || c.TLSKeyFile != tc.key || c.TLSSource != tc.from {
			t.Errorf("%s: pair %q %q from %q, want %q %q from %q", tc.name, c.TLSCertFile, c.TLSKeyFile, c.TLSSource, tc.cert, tc.key, tc.from)
		}
		switch err := c.TLSError(); {
		case tc.problem == "" && err != nil:
			t.Errorf("%s: TLSError = %v", tc.name, err)
		case tc.problem != "" && (err == nil || !strings.Contains(err.Error(), tc.problem)):
			t.Errorf("%s: TLSError = %v, want it to contain %q", tc.name, err, tc.problem)
		}
		warned := strings.Join(c.Warnings, "\n")
		if tc.warning != "" && !strings.Contains(warned, tc.warning) {
			t.Errorf("%s: warnings %q lack %q", tc.name, c.Warnings, tc.warning)
		}
		if tc.warning == "" && strings.Contains(warned, "TLS certificate") {
			t.Errorf("%s: unexpected warning %q", tc.name, c.Warnings)
		}
	}

	for _, half := range []params{
		with(base, "IRI_TLS_CERTIFICATE_FILE", hostCert),
		with(base, "IRI_TLS_KEY_FILE", hostKey),
		with(with(base, condor...), "IRI_TLS_CERTIFICATE_FILE", hostCert, "IRI_TLS_KEY_FILE", ""),
	} {
		if _, err := FromParams(half); err == nil || !strings.Contains(err.Error(), "must be set together") {
			t.Errorf("half a pair: %v", err)
		}
	}
}

func TestHostnameWarningCommonNameOnly(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "iri.example.org"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "cn-only.crt")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		t.Fatal(err)
	}
	got := hostnameWarning(path, "https://iri.example.org")
	if !strings.Contains(got, "no subject alternative names") || strings.Contains(got, "names iri.example.org, not") {
		t.Errorf("warning = %q", got)
	}
}
