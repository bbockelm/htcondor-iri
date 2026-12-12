// Package auth builds the configured bearer-token authenticators and
// chains them.
//
// Knobs (HTCondor configuration; <name> is an entry of IRI_AUTH_PROVIDERS):
//
//	IRI_AUTH_PROVIDERS                    names, space- or comma-separated, tried in order
//	IRI_AUTH_<name>_TYPE                  amsc_keycard or oidc (required)
//	IRI_AUTH_<name>_ISSUER                expected iss (required)
//	IRI_AUTH_<name>_AUDIENCE              accepted aud values, list (required; exact match)
//	IRI_AUTH_<name>_DISCOVERY_URL         default <ISSUER>/.well-known/openid-configuration
//	IRI_AUTH_<name>_JWKS_URL              overrides the discovery document's jwks_uri
//	IRI_AUTH_<name>_ALGORITHMS            accepted algorithms, list; asymmetric only
//	                                      (default: discovery's list, else RS256 ES256 RS384 RS512 ES384 ES512)
//	IRI_AUTH_<name>_LEEWAY                clock skew, seconds (default 30)
//	IRI_AUTH_<name>_JWKS_CACHE_TTL        seconds (default 3600)
//	IRI_AUTH_<name>_JWKS_MIN_REFRESH      seconds between unknown-kid refetches (default 30)
//	IRI_AUTH_<name>_HTTP_TIMEOUT          seconds (default 5)
//	IRI_AUTH_<name>_CA_FILE               extra PEM CA certificates for the issuer's HTTPS
//
// amsc_keycard only:
//
//	IRI_AUTH_<name>_PROJECT_MAP           project mapping file (required)
//	IRI_AUTH_<name>_REVOCATION_CHECK      bool (default true)
//	IRI_AUTH_<name>_REVOCATION_ZONE       default revoked.americansciencecloud.org
//	IRI_AUTH_<name>_REVOCATION_TIMEOUT    seconds (default 2)
//	IRI_AUTH_<name>_REVOCATION_RESOLVER   host:port of the DNS server to ask (default: system resolver)
//	IRI_AUTH_<name>_REVOCATION_FAIL_OPEN  bool (default true): accept, with a warning, when the
//	                                      lookup fails other than "not listed"; false refuses
//	IRI_AUTH_<name>_USERINFO_CHECK        bool (default false); fails closed
//	IRI_AUTH_<name>_USERINFO_URL          overrides the discovery document's userinfo_endpoint
//
// oidc only:
//
//	IRI_AUTH_<name>_MAPFILE               HTCondor mapfile (required)
//	IRI_AUTH_<name>_MAPFILE_METHOD        default SCITOKENS; the principal is "<iss>,<sub>"
package auth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-jose/go-jose/v4"

	"github.com/bbockelm/htcondor-iri/auth/amsc"
	"github.com/bbockelm/htcondor-iri/auth/jwtauth"
	"github.com/bbockelm/htcondor-iri/auth/oidc"
	"github.com/bbockelm/htcondor-iri/principal"
)

// Provider types.
const (
	TypeAmSCKeycard = "amsc_keycard"
	TypeOIDC        = "oidc"
)

// Lookup returns the value of a configuration knob and whether it is set.
type Lookup func(name string) (string, bool)

// ErrNoProviders is returned by FromConfig when IRI_AUTH_PROVIDERS is empty.
var ErrNoProviders = errors.New("auth: IRI_AUTH_PROVIDERS is empty")

// Option adjusts FromConfig.
type Option func(*options)

type options struct {
	logger   *slog.Logger
	now      func() time.Time
	resolver amsc.Resolver
	client   *http.Client
}

// WithLogger sets the logger (default slog.Default()).
func WithLogger(l *slog.Logger) Option { return func(o *options) { o.logger = l } }

// WithClock sets the clock (for tests).
func WithClock(now func() time.Time) Option { return func(o *options) { o.now = now } }

// WithResolver sets the DNS resolver for every amsc_keycard provider,
// overriding REVOCATION_RESOLVER (for tests).
func WithResolver(r amsc.Resolver) Option { return func(o *options) { o.resolver = r } }

// WithHTTPClient sets the HTTP client for every provider, overriding
// HTTP_TIMEOUT and CA_FILE (for tests).
func WithHTTPClient(c *http.Client) Option { return func(o *options) { o.client = c } }

// Issuing is an Authenticator bound to one issuer.
type Issuing interface {
	principal.Authenticator
	Issuer() string
}

type provider struct {
	name string
	typ  string
	auth Issuing
}

// Chain is an Authenticator over the configured providers. It reads the
// token's iss without trusting it, and offers the token only to the
// providers configured for that issuer, in configured order; the first to
// accept it wins.
type Chain struct {
	providers []provider
}

// ErrUnknownIssuer: no configured provider is for the token's issuer.
var ErrUnknownIssuer = errors.New("auth: no provider is configured for the token's issuer")

// Authenticate implements principal.Authenticator.
func (c *Chain) Authenticate(ctx context.Context, bearer string) (principal.Principal, error) {
	iss, err := jwtauth.PeekIssuer(bearer)
	if err != nil {
		return principal.Principal{}, err
	}
	var errs []error
	for _, p := range c.providers {
		if p.auth.Issuer() != iss {
			continue
		}
		pr, err := p.auth.Authenticate(ctx, bearer)
		if err == nil {
			return pr, nil
		}
		errs = append(errs, fmt.Errorf("%s: %w", p.name, err))
	}
	if len(errs) == 0 {
		return principal.Principal{}, fmt.Errorf("%w: %q", ErrUnknownIssuer, iss)
	}
	return principal.Principal{}, errors.Join(errs...)
}

// Providers returns the provider names in order.
func (c *Chain) Providers() []string {
	out := make([]string, len(c.providers))
	for i, p := range c.providers {
		out[i] = p.name
	}
	return out
}

// Provider returns the named provider's Authenticator.
func (c *Chain) Provider(name string) (Issuing, bool) {
	for _, p := range c.providers {
		if p.name == name {
			return p.auth, true
		}
	}
	return nil, false
}

// ProviderInfo is what a token must carry for one provider to accept it.
type ProviderInfo struct {
	Name       string
	Type       string // TypeAmSCKeycard or TypeOIDC
	Issuer     string
	Audiences  []string
	Algorithms []string // accepted signing algorithms
}

// verifying is an Authenticator whose verifier can be reached, to install
// temporary keys in its key source.
type verifying interface {
	Verifier() *jwtauth.Verifier
}

// ErrUnknownProvider: no provider of that name is configured.
var ErrUnknownProvider = errors.New("auth: no such provider")

// Info describes the named provider (names compare without case). Its
// accepted algorithms may come from the issuer's discovery document,
// which this fetches when it is not cached.
func (c *Chain) Info(ctx context.Context, name string) (ProviderInfo, error) {
	for _, p := range c.providers {
		if !strings.EqualFold(p.name, name) {
			continue
		}
		v, ok := p.auth.(verifying)
		if !ok {
			return ProviderInfo{}, fmt.Errorf("auth: provider %q takes no temporary keys", p.name)
		}
		ver := v.Verifier()
		return ProviderInfo{
			Name:       p.name,
			Type:       p.typ,
			Issuer:     p.auth.Issuer(),
			Audiences:  ver.Audiences(),
			Algorithms: ver.Algorithms(ctx),
		}, nil
	}
	return ProviderInfo{}, fmt.Errorf("%w: %q", ErrUnknownProvider, name)
}

// ErrAlgorithmNotAccepted: the provider does not accept tokens signed
// with the temporary key's algorithm.
var ErrAlgorithmNotAccepted = errors.New("auth: the provider does not accept this signing algorithm")

// InstallTemporaryKey adds a public key to the named provider's
// verification keys until expires, in memory only (see
// jwtauth.KeySource.AddTemporaryKey). key.Algorithm must be one the
// provider accepts. It returns the provider's description.
func (c *Chain) InstallTemporaryKey(ctx context.Context, name string, key jose.JSONWebKey, expires time.Time, note string) (ProviderInfo, error) {
	info, err := c.Info(ctx, name)
	if err != nil {
		return info, err
	}
	if !slices.Contains(info.Algorithms, key.Algorithm) {
		return info, fmt.Errorf("%w: %q (accepted: %s)", ErrAlgorithmNotAccepted, key.Algorithm, strings.Join(info.Algorithms, ", "))
	}
	for _, p := range c.providers {
		if p.name == info.Name {
			ks := p.auth.(verifying).Verifier().Keys()
			err := ks.AddTemporaryKey(jwtauth.TemporaryKey{Key: key, Expires: expires, Note: note})
			return info, err
		}
	}
	return info, fmt.Errorf("%w: %q", ErrUnknownProvider, name)
}

// FromConfig builds every provider in IRI_AUTH_PROVIDERS. Any error in any
// provider's configuration fails the whole call.
func FromConfig(lookup Lookup, opts ...Option) (*Chain, error) {
	o := options{logger: slog.Default()}
	for _, f := range opts {
		f(&o)
	}
	names := splitList(get(lookup, "IRI_AUTH_PROVIDERS"))
	if len(names) == 0 {
		return nil, ErrNoProviders
	}
	c := &Chain{}
	seen := map[string]bool{}
	for _, name := range names {
		if seen[strings.ToLower(name)] {
			return nil, fmt.Errorf("auth: provider %q is listed twice", name)
		}
		seen[strings.ToLower(name)] = true
		a, err := build(lookup, name, o)
		if err != nil {
			return nil, err
		}
		typ := strings.ToLower(get(lookup, "IRI_AUTH_"+name+"_TYPE"))
		c.providers = append(c.providers, provider{name: name, typ: typ, auth: a})
	}
	return c, nil
}

type knobs struct {
	lookup Lookup
	prefix string
	errs   []error
}

func (k *knobs) str(suffix string) string { return get(k.lookup, k.prefix+suffix) }

func (k *knobs) list(suffix string) []string { return splitList(k.str(suffix)) }

func (k *knobs) seconds(suffix string) time.Duration {
	v := k.str(suffix)
	if v == "" {
		return 0
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || f < 0 {
		k.errs = append(k.errs, fmt.Errorf("%s%s: %q is not a number of seconds", k.prefix, suffix, v))
		return 0
	}
	return time.Duration(f * float64(time.Second))
}

func (k *knobs) boolean(suffix string, def bool) bool {
	v := strings.ToLower(k.str(suffix))
	switch v {
	case "":
		return def
	case "true", "yes", "1", "on", "t":
		return true
	case "false", "no", "0", "off", "f":
		return false
	}
	k.errs = append(k.errs, fmt.Errorf("%s%s: %q is not a boolean", k.prefix, suffix, v))
	return def
}

func (k *knobs) require(suffix string) string {
	v := k.str(suffix)
	if v == "" {
		k.errs = append(k.errs, fmt.Errorf("%s%s is required", k.prefix, suffix))
	}
	return v
}

func build(lookup Lookup, name string, o options) (Issuing, error) {
	k := &knobs{lookup: lookup, prefix: "IRI_AUTH_" + name + "_"}
	typ := strings.ToLower(k.require("TYPE"))
	issuer := k.require("ISSUER")
	auds := k.list("AUDIENCE")
	if len(auds) == 0 {
		k.errs = append(k.errs, fmt.Errorf("%sAUDIENCE is required", k.prefix))
	}
	client := o.client
	if client == nil {
		timeout := k.seconds("HTTP_TIMEOUT")
		if timeout == 0 {
			timeout = amsc.DefaultHTTPTimeout
		}
		var err error
		client, err = jwtauth.HTTPClient(k.str("CA_FILE"), timeout)
		if err != nil {
			k.errs = append(k.errs, fmt.Errorf("%sCA_FILE: %w", k.prefix, err))
		}
	}
	logger := o.logger.With("provider", name)

	var build func() (Issuing, error)
	switch typ {
	case TypeAmSCKeycard:
		cfg := amsc.Config{
			Name:                   name,
			Issuer:                 issuer,
			Audiences:              auds,
			DiscoveryURL:           k.str("DISCOVERY_URL"),
			JWKSURL:                k.str("JWKS_URL"),
			Algorithms:             k.list("ALGORITHMS"),
			Leeway:                 k.seconds("LEEWAY"),
			JWKSCacheTTL:           k.seconds("JWKS_CACHE_TTL"),
			JWKSMinRefresh:         k.seconds("JWKS_MIN_REFRESH"),
			ProjectMapFile:         k.require("PROJECT_MAP"),
			DisableRevocationCheck: !k.boolean("REVOCATION_CHECK", true),
			RevocationZone:         k.str("REVOCATION_ZONE"),
			RevocationTimeout:      k.seconds("REVOCATION_TIMEOUT"),
			RevocationFailOpen:     k.boolean("REVOCATION_FAIL_OPEN", true),
			UserinfoCheck:          k.boolean("USERINFO_CHECK", false),
			UserinfoURL:            k.str("USERINFO_URL"),
			HTTPClient:             client,
			Logger:                 logger,
			Now:                    o.now,
			Resolver:               o.resolver,
		}
		if cfg.Resolver == nil {
			if addr := k.str("REVOCATION_RESOLVER"); addr != "" {
				cfg.Resolver = amsc.ResolverAt(addr)
			}
		}
		if lw := k.str("LEEWAY"); lw == "0" {
			cfg.Leeway = -1
		}
		build = func() (Issuing, error) { return amsc.New(cfg) }
	case TypeOIDC:
		cfg := oidc.Config{
			Name:           name,
			Issuer:         issuer,
			Audiences:      auds,
			DiscoveryURL:   k.str("DISCOVERY_URL"),
			JWKSURL:        k.str("JWKS_URL"),
			Algorithms:     k.list("ALGORITHMS"),
			Leeway:         k.seconds("LEEWAY"),
			JWKSCacheTTL:   k.seconds("JWKS_CACHE_TTL"),
			JWKSMinRefresh: k.seconds("JWKS_MIN_REFRESH"),
			Mapfile:        k.require("MAPFILE"),
			MapfileMethod:  k.str("MAPFILE_METHOD"),
			HTTPClient:     client,
			Logger:         logger,
			Now:            o.now,
		}
		if lw := k.str("LEEWAY"); lw == "0" {
			cfg.Leeway = -1
		}
		build = func() (Issuing, error) { return oidc.New(cfg) }
	case "":
	default:
		k.errs = append(k.errs, fmt.Errorf("%sTYPE: unknown type %q (want %s or %s)",
			k.prefix, typ, TypeAmSCKeycard, TypeOIDC))
	}
	if len(k.errs) > 0 {
		return nil, fmt.Errorf("auth: provider %q: %w", name, errors.Join(k.errs...))
	}
	a, err := build()
	if err != nil {
		return nil, fmt.Errorf("auth: provider %q: %w", name, err)
	}
	return a, nil
}

func get(lookup Lookup, name string) string {
	v, ok := lookup(name)
	if !ok {
		return ""
	}
	return strings.TrimSpace(v)
}

func splitList(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' })
}
