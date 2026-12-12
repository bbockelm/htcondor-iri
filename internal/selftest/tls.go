package selftest

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/url"
	"time"

	"github.com/bbockelm/htcondor-iri/internal/config"
)

// CertExpiryWarn is how close to its expiry a certificate draws a warning.
const CertExpiryWarn = 14 * 24 * time.Hour

func checkTLS(ctx context.Context, r *Report, e *Env) {
	const g = "tls"
	cfg := e.Config
	host, port := "", ""
	var pub *url.URL
	if cfg.PublicURL != "" {
		if u, err := url.Parse(cfg.PublicURL); err == nil {
			pub = u
			host, port = u.Hostname(), u.Port()
		}
	}
	if err := cfg.TLSError(); err != nil {
		r.Fail(g, "certificate", "name a readable certificate and key in IRI_TLS_CERTIFICATE_FILE and IRI_TLS_KEY_FILE, "+
			"or set both to nothing to serve plain HTTP behind a TLS proxy", "%v", err)
		return
	}
	if cfg.TLSCertFile != "" {
		// cfg.TLSSource names the knobs the pair came from: IRI_TLS_* or,
		// when those are unset, the host's AUTH_SSL_SERVER_*.
		pair, err := tls.LoadX509KeyPair(cfg.TLSCertFile, cfg.TLSKeyFile)
		if err != nil {
			r.Fail(g, "certificate", cfg.TLSSource+" must be a matching PEM certificate chain and key, readable by root",
				"%v", err)
			return
		}
		chain, err := parseChain(pair.Certificate)
		if err != nil {
			r.Fail(g, "certificate", cfg.TLSSource+" must hold PEM certificates", "%v", err)
			return
		}
		checkChain(r, e, cfg.TLSCertFile, chain, host)
		return
	}
	if pub == nil || pub.Scheme != "https" {
		fix := "set IRI_TLS_CERTIFICATE_FILE and IRI_TLS_KEY_FILE, or serve the API through an HTTPS proxy and set IRI_PUBLIC_URL to its https URL"
		if cfg.Topology == config.TopologyRemote {
			r.Fail(g, "listener", fix, "the listener is plain HTTP and IRI_PUBLIC_URL is not https: the schedd's host fetches the issuer's keys over HTTPS only")
		} else {
			r.Warn(g, "listener", fix, "the listener is plain HTTP and IRI_PUBLIC_URL is not https: bearer tokens cross the network in the clear")
		}
		return
	}
	// TLS is terminated in front of the server: inspect what it serves.
	if port == "" {
		port = "443"
	}
	tctx, cancel := e.timeout(ctx)
	defer cancel()
	d := tls.Dialer{Config: &tls.Config{ServerName: host, InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}} //nolint:gosec // the chain is verified below, to report why it fails
	conn, err := d.DialContext(tctx, "tcp", net.JoinHostPort(host, port))
	if err != nil {
		r.Warn(g, "certificate", "check that "+cfg.PublicURL+" reaches this server", "could not reach %s to inspect its certificate: %v", cfg.PublicURL, err)
		return
	}
	defer func() { _ = conn.Close() }()
	certs := conn.(*tls.Conn).ConnectionState().PeerCertificates
	checkChain(r, e, cfg.PublicURL, certs, host)
}

func parseChain(der [][]byte) ([]*x509.Certificate, error) {
	var out []*x509.Certificate
	for _, b := range der {
		c, err := x509.ParseCertificate(b)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	if len(out) == 0 {
		return nil, errors.New("no certificate")
	}
	return out, nil
}

// checkChain checks validity dates, the name and the chain of the leaf
// certificate where serves.
func checkChain(r *Report, e *Env, where string, chain []*x509.Certificate, host string) {
	const g = "tls"
	leaf := chain[0]
	now := e.Now()
	renew := "renew the certificate"
	switch left := leaf.NotAfter.Sub(now); {
	case now.Before(leaf.NotBefore):
		r.Fail(g, "validity", "check this host's clock, or install a current certificate", "%s: the certificate is not valid until %s", where, leaf.NotBefore.UTC().Format(time.RFC3339))
	case left <= 0:
		r.Fail(g, "validity", renew, "%s: the certificate expired %s", where, leaf.NotAfter.UTC().Format(time.RFC3339))
	case left < CertExpiryWarn:
		r.Warn(g, "validity", renew, "%s: the certificate expires in %s (%s)", where, left.Round(time.Hour), leaf.NotAfter.UTC().Format(time.RFC3339))
	default:
		r.Pass(g, "validity", "%s: valid until %s (%d days)", where, leaf.NotAfter.UTC().Format("2006-01-02"), int(left.Hours()/24))
	}
	if host == "" {
		r.Warn(g, "name", "set IRI_PUBLIC_URL to the URL clients use", "IRI_PUBLIC_URL is unset, so the certificate's name cannot be checked (it names %v)", leaf.DNSNames)
	} else if err := leaf.VerifyHostname(host); err != nil {
		r.Fail(g, "name", "use a certificate whose subjectAltName includes "+host, "the certificate does not name %s, the host in IRI_PUBLIC_URL: %v", host, err)
	} else {
		r.Pass(g, "name", "the certificate names %s", host)
	}
	inter := x509.NewCertPool()
	for _, c := range chain[1:] {
		inter.AddCert(c)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{Intermediates: inter, CurrentTime: now}); err != nil {
		var ua x509.UnknownAuthorityError
		if errors.As(err, &ua) {
			r.Warn(g, "chain", "clients, and off-host the schedd's host, must trust the issuing CA; a certificate from a public CA needs no client setup",
				"%s: issued by %q, which this host's trust store does not hold", where, leaf.Issuer.CommonName)
			return
		}
		r.Fail(g, "chain", "include the intermediate certificates in IRI_TLS_CERTIFICATE_FILE", "%s: %v", where, err)
		return
	}
	r.Pass(g, "chain", "%s: the chain verifies against this host's trust store", where)
}
