package config

import (
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
)

// The knobs a TLS key pair comes from.
const (
	tlsCertKnob     = "IRI_TLS_CERTIFICATE_FILE"
	tlsKeyKnob      = "IRI_TLS_KEY_FILE"
	condorCertKnob  = "AUTH_SSL_SERVER_CERTFILE"
	condorKeyKnob   = "AUTH_SSL_SERVER_KEYFILE"
	tlsSourceIRI    = tlsCertKnob + "/" + tlsKeyKnob
	tlsSourceCondor = condorCertKnob + "/" + condorKeyKnob
)

// TLSPair is one certificate chain and its private key, both PEM files.
type TLSPair struct {
	Cert, Key string
}

// readTLS fills c.TLSCertFile, c.TLSKeyFile and c.TLSSource.
//
// IRI_TLS_CERTIFICATE_FILE and IRI_TLS_KEY_FILE name the key pair. When
// neither is in the configuration they default to the host's HTCondor
// certificate, AUTH_SSL_SERVER_CERTFILE and AUTH_SSL_SERVER_KEYFILE. Each
// is a comma-separated list, as HTCondor's are: the n-th certificate goes
// with the n-th key, and of the pairs whose files both open for reading
// the last is used, the one HTCondor's daemons present. Set to nothing (`IRI_TLS_CERTIFICATE_FILE =`), they turn TLS
// off. When pairs are named but none opens, c.TLSProblem says why and the
// server refuses to listen (TLSError).
func (r *reader) readTLS(c *Config) {
	cert, certSet := r.raw(tlsCertKnob)
	key, keySet := r.raw(tlsKeyKnob)
	c.TLSSource = tlsSourceIRI
	switch {
	case certSet || keySet:
		if (cert == "") != (key == "") {
			r.errf(tlsCertKnob, "%s and %s must be set together", tlsCertKnob, tlsKeyKnob)
			return
		}
	default:
		cert, _ = r.raw(condorCertKnob)
		key, _ = r.raw(condorKeyKnob)
		c.TLSSource = tlsSourceCondor
	}
	pairs := zipPairs(cert, key)
	if len(pairs) == 0 {
		c.TLSSource = ""
		return
	}
	p, problem := lastReadable(pairs)
	if problem != "" {
		c.TLSProblem = fmt.Sprintf("%s: no key pair is readable (%s). Name a certificate and key in %s, "+
			"or set both to nothing to serve plain HTTP behind a TLS proxy", c.TLSSource, problem, tlsSourceIRI)
		return
	}
	c.TLSCertFile, c.TLSKeyFile = p.Cert, p.Key
	if w := hostnameWarning(p.Cert, c.PublicURL); w != "" {
		c.Warnings = append(c.Warnings, w)
	}
}

// raw reads a knob, telling an absent knob from one set to nothing.
func (r *reader) raw(name string) (string, bool) {
	if r.p == nil {
		return "", false
	}
	v, ok := r.p.Get(name)
	return strings.TrimSpace(v), ok
}

func splitPaths(s string) []string {
	var out []string
	for _, f := range strings.Split(s, ",") {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}
	return out
}

// zipPairs pairs the n-th certificate with the n-th key; entries past the
// shorter list are ignored, as HTCondor ignores them.
func zipPairs(certs, keys string) []TLSPair {
	cs, ks := splitPaths(certs), splitPaths(keys)
	out := make([]TLSPair, min(len(cs), len(ks)))
	for i := range out {
		out[i] = TLSPair{Cert: cs[i], Key: ks[i]}
	}
	return out
}

// lastReadable returns the last pair whose files both open for reading,
// or a description of why each failed. HTCondor loads every readable pair
// in turn, so the last one is the certificate its daemons present.
func lastReadable(pairs []TLSPair) (TLSPair, string) {
	var why []string
	for i := len(pairs) - 1; i >= 0; i-- {
		p := pairs[i]
		err := readable(p.Cert)
		if err == nil {
			err = readable(p.Key)
		}
		if err == nil {
			return p, ""
		}
		why = append([]string{err.Error()}, why...)
	}
	return TLSPair{}, strings.Join(why, "; ")
}

func readable(path string) error {
	f, err := os.Open(path)
	if err != nil {
		var pe *os.PathError
		if errors.As(err, &pe) {
			return fmt.Errorf("%s: %w", path, pe.Err)
		}
		return err
	}
	return f.Close()
}

// hostnameWarning warns when the certificate in path does not name the
// host of publicURL, so that clients would refuse it.
func hostnameWarning(path, publicURL string) string {
	u, err := url.Parse(publicURL)
	if publicURL == "" || err != nil || u.Hostname() == "" {
		return ""
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	block, _ := pem.Decode(b)
	if block == nil {
		return ""
	}
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return ""
	}
	host := u.Hostname()
	if err := leaf.VerifyHostname(host); err != nil {
		names := leaf.DNSNames
		for _, ip := range leaf.IPAddresses {
			names = append(names, ip.String())
		}
		if len(names) == 0 {
			// Clients match only subject alternative names, never the
			// common name.
			return fmt.Sprintf("the TLS certificate %s has no subject alternative names (its common name %q is not used for matching), so it does not name %s (IRI_PUBLIC_URL): clients will refuse it",
				path, leaf.Subject.CommonName, host)
		}
		return fmt.Sprintf("the TLS certificate %s names %s, not %s (IRI_PUBLIC_URL): clients will refuse it",
			path, strings.Join(names, ", "), host)
	}
	return ""
}

// TLSError is why the server cannot serve HTTPS as configured: key pairs
// are named but none is readable. nil when it can, or when TLS is off.
func (c *Config) TLSError() error {
	if c.TLSProblem == "" {
		return nil
	}
	return errors.New(c.TLSProblem)
}
