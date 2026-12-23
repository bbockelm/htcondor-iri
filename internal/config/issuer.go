package config

import (
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bbockelm/htcondor-iri/store/keystore"
)

// Default issuer algorithms. Keys for the standby algorithms are published
// beside the signing key's, so switching to one of them needs no lead.
const (
	DefaultIssuerAlgorithm = keystore.RS256
	DefaultIssuerStandby   = keystore.RS256 + ", " + keystore.MLDSA44
)

// Issuer configures the off-host SciTokens issuer (IRI_ISSUER_*). It is
// read only in the REMOTE topology with IRI_USER_CREDENTIALS = issuer.
type Issuer struct {
	// URL (IRI_ISSUER_URL) is the "iss" claim, an https URL. Default:
	// IRI_PUBLIC_URL + "/issuer".
	URL string
	// Audience (IRI_ISSUER_AUDIENCE) is the "aud" claim; the schedd host
	// must list it in SCITOKENS_SERVER_AUDIENCE unless it is ANY. Default:
	// the host part of IRI_SCHEDD_NAME.
	Audience string
	// Algorithm (IRI_ISSUER_ALGORITHM) signs the tokens: RS256 (default),
	// ES256, ML-DSA-44, ML-DSA-65 or ML-DSA-87.
	Algorithm string
	// Standby (IRI_ISSUER_STANDBY_ALGORITHMS) are algorithms whose keys
	// are kept and published without signing. Default "RS256, ML-DSA-44";
	// Algorithm itself is dropped from the list. Keys of any algorithm in
	// neither are no longer published or used.
	Standby []string
	// TokenLifetime (IRI_ISSUER_TOKEN_LIFETIME, seconds) of each token.
	// Default 1200.
	TokenLifetime time.Duration
	// KeyLead (IRI_ISSUER_KEY_LEAD, seconds) is how long a rotated-in key
	// is published before it signs. Default 900: longer than the 600 s
	// for which scitokens-cpp trusts its cached key set before refetching
	// it, so no token names a key a schedd has not yet fetched.
	KeyLead time.Duration
	// ServiceUser (IRI_SERVICE_USER) is the server's own account, the
	// subject of its service tokens. Default htcondor-iri.
	ServiceUser string
}

// Algorithms are the algorithms whose keys are kept and published: the
// signing algorithm, then the standby algorithms.
func (i Issuer) Algorithms() []string {
	return append([]string{i.Algorithm}, i.Standby...)
}

// KeyRetain is how long a key stays published after its successor starts
// signing: a token signed just before the switch must stay verifiable
// until it expires.
func (i Issuer) KeyRetain() time.Duration {
	return i.TokenLifetime + 5*time.Minute
}

func readIssuer(r *reader, c *Config) Issuer {
	is := Issuer{
		URL:         strings.TrimRight(r.str("IRI_ISSUER_URL", ""), "/"),
		Audience:    r.str("IRI_ISSUER_AUDIENCE", scheddHost(c.ScheddName)),
		Algorithm:   r.str("IRI_ISSUER_ALGORITHM", DefaultIssuerAlgorithm),
		ServiceUser: r.str("IRI_SERVICE_USER", "htcondor-iri"),
	}
	if a, ok := keystore.CanonicalAlgorithm(is.Algorithm); ok {
		is.Algorithm = a
	} else {
		r.errf("IRI_ISSUER_ALGORITHM", "%q is not one of %s", is.Algorithm, strings.Join(keystore.Algorithms, ", "))
	}
	is.Standby = []string{}
	raw := r.str("IRI_ISSUER_STANDBY_ALGORITHMS", DefaultIssuerStandby)
	for _, name := range strings.FieldsFunc(raw, func(c rune) bool { return c == ',' || c == ' ' || c == '\t' }) {
		a, ok := keystore.CanonicalAlgorithm(name)
		switch {
		case !ok:
			r.errf("IRI_ISSUER_STANDBY_ALGORITHMS", "%q is not one of %s", name, strings.Join(keystore.Algorithms, ", "))
		case a != is.Algorithm && !slices.Contains(is.Standby, a):
			is.Standby = append(is.Standby, a)
		}
	}
	is.TokenLifetime = r.seconds("IRI_ISSUER_TOKEN_LIFETIME", 1200)
	is.KeyLead = r.seconds("IRI_ISSUER_KEY_LEAD", 900)
	if c.Topology != TopologyRemote {
		return is
	}
	if c.UserCredentials == UserCredentialsHTCondorAPI {
		if is.ServiceUser == "" || strings.ContainsAny(is.ServiceUser, "@ \t") {
			r.errf("IRI_SERVICE_USER", "%q is not a local account name", is.ServiceUser)
		}
		return is
	}
	if is.URL == "" && c.PublicURL != "" {
		is.URL = c.PublicURL + "/issuer"
	}
	switch u, err := url.Parse(is.URL); {
	case is.URL == "":
		r.errf("IRI_ISSUER_URL", "is required in REMOTE topology (or set IRI_PUBLIC_URL)")
	case err != nil || u.Scheme != "https" || u.Host == "" || u.RawQuery != "" || u.Fragment != "":
		r.errf("IRI_ISSUER_URL", "%q must be an https URL without query or fragment: the schedd host's SciTokens library fetches its keys over https only", is.URL)
	case strings.HasPrefix(u.Path+"/", "/api/"):
		r.errf("IRI_ISSUER_URL", "%q: the issuer's path must not lie under /api", is.URL)
	}
	if is.Audience == "" {
		r.errf("IRI_ISSUER_AUDIENCE", "is required when IRI_SCHEDD_NAME does not name the schedd's host (use ANY to accept any audience)")
	}
	if is.ServiceUser == "" || strings.ContainsAny(is.ServiceUser, "@ \t") {
		r.errf("IRI_SERVICE_USER", "%q is not a local account name", is.ServiceUser)
	}
	return is
}

// scheddHost is the host part of a schedd name ("name@host" or "host").
func scheddHost(name string) string {
	if i := strings.LastIndexByte(name, '@'); i >= 0 {
		name = name[i+1:]
	}
	return name
}

// seconds reads a positive number of seconds.
func (r *reader) seconds(knob string, def int64) time.Duration {
	raw := r.str(knob, strconv.FormatInt(def, 10))
	secs, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || secs <= 0 {
		r.errf(knob, "must be a positive number of seconds, not %q", raw)
		return time.Duration(def) * time.Second
	}
	return time.Duration(secs) * time.Second
}
