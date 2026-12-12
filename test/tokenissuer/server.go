package tokenissuer

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// Server is an Issuer served by an httptest server.
type Server struct {
	*Issuer
	HTTP *httptest.Server
}

// Client returns an HTTP client that trusts the server (also for TLS).
func (s *Server) Client() *http.Client { return s.HTTP.Client() }

// DiscoveryURL returns the server's discovery document URL.
func (s *Server) DiscoveryURL() string { return s.URL() + DiscoveryPath }

// JWKSURL returns the server's JWKS URL.
func (s *Server) JWKSURL() string { return s.URL() + JWKSPath }

// Start serves a new issuer over HTTPS (or HTTP if !useTLS) for the
// duration of the test and sets its URL to the server's.
func Start(tb testing.TB, opts Options, useTLS bool) *Server {
	tb.Helper()
	iss, err := New(opts)
	if err != nil {
		tb.Fatalf("tokenissuer: %v", err)
	}
	var srv *httptest.Server
	if useTLS {
		srv = httptest.NewTLSServer(iss.Handler())
	} else {
		srv = httptest.NewServer(iss.Handler())
	}
	tb.Cleanup(srv.Close)
	iss.SetURL(srv.URL)
	return &Server{Issuer: iss, HTTP: srv}
}

// SelfSignedCert returns a TLS certificate for the given hosts (IP
// addresses or names) and its PEM, to serve the issuer over HTTPS out of
// process. Clients trust it by loading the PEM as a CA.
func SelfSignedCert(hosts []string) (tls.Certificate, []byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	serial, err := rand.Int(rand.Reader, big.NewInt(1<<62))
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "iri-test-issuer"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(30 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	for _, h := range hosts {
		if ip := net.ParseIP(h); ip != nil {
			tmpl.IPAddresses = append(tmpl.IPAddresses, ip)
		} else {
			tmpl.DNSNames = append(tmpl.DNSNames, h)
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	certPEM := pemEncode("CERTIFICATE", der)
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	cert, err := tls.X509KeyPair(certPEM, pemEncode("EC PRIVATE KEY", keyDER))
	return cert, certPEM, err
}

func pemEncode(typ string, der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der})
}

// CertPEM returns the TLS server's certificate in PEM form (nil for a
// plain HTTP server), for clients configured with a CA file.
func (s *Server) CertPEM() []byte {
	c := s.HTTP.Certificate()
	if c == nil {
		return nil
	}
	return pemEncode("CERTIFICATE", c.Raw)
}
