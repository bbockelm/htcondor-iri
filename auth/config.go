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
//	IRI_AUTH_<name>_PROJECT_MAP           project mapping file (this, MAPPING_URL or both;
//	                                      the file is looked up first)
//	IRI_AUTH_<name>_REVOCATION_CHECK      bool (default true)
//	IRI_AUTH_<name>_REVOCATION_ZONE       default revoked.americansciencecloud.org
//	IRI_AUTH_<name>_REVOCATION_TIMEOUT    seconds (default 2)
//	IRI_AUTH_<name>_REVOCATION_RESOLVER   host:port of the DNS server to ask (default: system resolver)
//	IRI_AUTH_<name>_REVOCATION_FAIL_OPEN  bool (default true): accept, with a warning, when the
//	                                      lookup fails other than "not listed"; false refuses
//	IRI_AUTH_<name>_USERINFO_CHECK        bool (default false); fails closed
//	IRI_AUTH_<name>_USERINFO_URL          overrides the discovery document's userinfo_endpoint
//
// oidc only (MAPFILE, MAPPING_URL or both; the mapfile is looked up first):
//
//	IRI_AUTH_<name>_MAPFILE               HTCondor mapfile
//	IRI_AUTH_<name>_MAPFILE_METHOD        default SCITOKENS; the principal is "<iss>,<sub>"
//
// Both types, linked identities (package identity):
//
//	IRI_AUTH_<name>_LINKS                 bool (default false): map tokens through links, and let
//	                                      users link identities of this issuer
//	IRI_AUTH_<name>_LINK_CLIENT_ID        the client for browser links; without it, token proof only
//	IRI_AUTH_<name>_LINK_CLIENT_SECRET_FILE  its secret (none: a public client)
//	IRI_AUTH_<name>_LINK_MAX_AGE          seconds since the issuer login, for a browser link (default 300)
//	IRI_AUTH_<name>_LINK_REQUIRE_AUTH_TIME  bool (default true)
//	IRI_AUTH_<name>_LINK_TOKEN_MAX_AGE    seconds since iat, for a token proof (default 300)
//	IRI_AUTH_<name>_LINK_AUDIENCE         the one audience a token proof must carry
//
// htcondor_api (a login provider only; it authenticates no bearer token):
//
//	IRI_AUTH_<name>_ISSUER                htcondor-api's OAuth2 issuer (required)
//	IRI_AUTH_<name>_WHOAMI_URL            default <ISSUER>/api/v1/whoami
//	IRI_AUTH_<name>_HTTP_TIMEOUT, _CA_FILE  as above
//
// Both bearer types (amsc_keycard always sends amsc_project_context too):
//
//	IRI_AUTH_<name>_MAPPING_URL           https mapping service (package mapcallout)
//	IRI_AUTH_<name>_MAPPING_TOKEN_FILE    bearer credential sent to it; reread when it changes
//	IRI_AUTH_<name>_MAPPING_CLAIMS        token claims sent beside iss and sub, list
//	IRI_AUTH_<name>_MAPPING_TIMEOUT       seconds (default 5)
//	IRI_AUTH_<name>_MAPPING_CACHE_TTL     seconds a mapped answer is kept (default 300; 0 off)
//	IRI_AUTH_<name>_MAPPING_NEGATIVE_CACHE_TTL  seconds an unmapped answer is kept (default 60; 0 off)
//	IRI_AUTH_<name>_MAPPING_CA_FILE       extra PEM CA certificates for the service's HTTPS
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
	"github.com/bbockelm/htcondor-iri/auth/htcapi"
	"github.com/bbockelm/htcondor-iri/auth/jwtauth"
	"github.com/bbockelm/htcondor-iri/auth/mapcallout"
	"github.com/bbockelm/htcondor-iri/auth/oidc"
	"github.com/bbockelm/htcondor-iri/identity"
	"github.com/bbockelm/htcondor-iri/principal"
)

// Provider types.
const (
	TypeAmSCKeycard  = "amsc_keycard"
	TypeOIDC         = "oidc"
	TypeHTCondorAPI  = "htcondor_api"
	defaultLinkAge   = 300 * time.Second
	linkSecretMaxLen = 4096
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
	links    jwtauth.Links
}

// WithLinks sets the identity links the providers with LINKS = true map
// tokens through.
func WithLinks(l jwtauth.Links) Option { return func(o *options) { o.links = l } }

// WithLogger sets the logger (default slog.Default()).
func WithLogger(l *slog.Logger) Option { return func(o *options) { o.logger = l } }

// WithClock sets the clock (for tests).
func WithClock(now func() time.Time) Option { return func(o *options) { o.now = now } }

// WithResolver sets the DNS resolver for every amsc_keycard provider,
// overriding REVOCATION_RESOLVER (for tests).
func WithResolver(r amsc.Resolver) Option { return func(o *options) { o.resolver = r } }

// WithHTTPClient sets the HTTP client for every provider and mapping
// service, overriding HTTP_TIMEOUT, CA_FILE and MAPPING_CA_FILE (for
// tests).
func WithHTTPClient(c *http.Client) Option { return func(o *options) { o.client = c } }

// Issuing is an Authenticator bound to one issuer.
type Issuing interface {
	principal.Authenticator
	Issuer() string
}

type provider struct {
	name  string
	typ   string
	auth  Issuing
	links LinkSettings
}

// LinkSettings are a provider's linking knobs (IRI_AUTH_<p>_LINK*).
type LinkSettings struct {
	Provider string
	Type     string
	Issuer   string
	// Enabled is IRI_AUTH_<p>_LINKS.
	Enabled bool
	// ClientID and ClientSecretFile are the browser-link client; no
	// client: token proof only.
	ClientID         string
	ClientSecretFile string
	// MaxAge bounds the age of the issuer login of a browser link.
	MaxAge time.Duration
	// RequireAuthTime refuses a browser link whose ID token has no
	// auth_time (iat stands in when false).
	RequireAuthTime bool
	// TokenMaxAge bounds the age (iat, and auth_time when present) of a
	// token proof.
	TokenMaxAge time.Duration
	// Audience, when set, is the one aud a token proof must carry;
	// otherwise any of the provider's audiences.
	Audience string
	// Leeway is the provider's clock-skew allowance.
	Leeway time.Duration
}

// Chain is an Authenticator over the configured providers. It reads the
// token's iss without trusting it, and offers the token only to the
// providers configured for that issuer, in configured order; the first to
// accept it wins.
type Chain struct {
	providers []provider
	// privileged are the local accounts a token signed by a temporary key
	// never maps to.
	privileged map[string]bool
	// reserved are the accounts no link or mapping service answer may
	// name.
	reserved identity.Reserved
	log      *slog.Logger
}

// ProviderError is a provider's refusal of a token: the chain's error
// holds one for each provider the token was offered to.
type ProviderError struct {
	// Provider is the IRI_AUTH_PROVIDERS entry.
	Provider string
	Err      error
}

func (e *ProviderError) Error() string { return e.Provider + ": " + e.Err.Error() }

func (e *ProviderError) Unwrap() error { return e.Err }

// ErrUnknownIssuer: no configured provider is for the token's issuer.
var ErrUnknownIssuer = errors.New("auth: no provider is configured for the token's issuer")

// ErrTestKeyPrivileged: a token signed by a temporary key maps to an
// account test tokens may not act as.
var ErrTestKeyPrivileged = errors.New("auth: a test token may not act as a privileged account")

// privilegedAccounts are the accounts test tokens may not act as: root,
// condor, the server's own account (IRI_SERVICE_USER), the schedd's queue
// super-users (QUEUE_SUPER_USERS), without their @domain, and the
// server's administrators (IRI_ADMINS, or IRI_WEB_ADMINS when it is not
// set).
func privilegedAccounts(lookup Lookup) map[string]bool {
	out := map[string]bool{"root": true, "condor": true}
	svc := get(lookup, "IRI_SERVICE_USER")
	if svc == "" {
		svc = "htcondor-iri"
	}
	out[svc] = true
	for _, u := range splitList(get(lookup, "QUEUE_SUPER_USERS")) {
		local, _, _ := strings.Cut(u, "@")
		if local != "" {
			out[local] = true
		}
	}
	admins, ok := lookup("IRI_ADMINS")
	if !ok {
		admins = get(lookup, "IRI_WEB_ADMINS")
	}
	for _, u := range splitList(admins) {
		out[u] = true
	}
	return out
}

// PrivilegedAccounts lists the accounts test tokens may not act as.
func (c *Chain) PrivilegedAccounts() []string {
	out := make([]string, 0, len(c.privileged))
	for u := range c.privileged {
		out = append(out, u)
	}
	slices.Sort(out)
	return out
}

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
		if err == nil && pr.TestKey != "" && c.privileged[pr.LocalUser] {
			c.log.Warn("auth: test token refused: it maps to a privileged account",
				"provider", p.name, "sub", pr.Subject, "user", pr.LocalUser, "kid", pr.TestKey)
			err = fmt.Errorf("%w: %s", ErrTestKeyPrivileged, pr.LocalUser)
		}
		if err == nil {
			return pr, nil
		}
		errs = append(errs, &ProviderError{Provider: p.name, Err: err})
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

// Provider returns the named provider's Authenticator (names compare
// without case).
func (c *Chain) Provider(name string) (Issuing, bool) {
	for _, p := range c.providers {
		if strings.EqualFold(p.name, name) {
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
func (c *Chain) InstallTemporaryKey(ctx context.Context, name string, key jose.JSONWebKey, expires time.Time, subject, note string) (ProviderInfo, error) {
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
			err := ks.AddTemporaryKey(jwtauth.TemporaryKey{Key: key, Expires: expires, Subject: subject, Note: note})
			return info, err
		}
	}
	return info, fmt.Errorf("%w: %q", ErrUnknownProvider, name)
}

// RemoveTemporaryKey removes the temporary key kid from the named
// provider.
func (c *Chain) RemoveTemporaryKey(ctx context.Context, name, kid, why string) (ProviderInfo, error) {
	info, err := c.Info(ctx, name)
	if err != nil {
		return info, err
	}
	for _, p := range c.providers {
		if p.name == info.Name {
			return info, p.auth.(verifying).Verifier().Keys().RemoveTemporaryKey(kid, why)
		}
	}
	return info, fmt.Errorf("%w: %q", ErrUnknownProvider, name)
}

// DropTemporaryKeys removes every provider's temporary keys and returns
// how many there were.
func (c *Chain) DropTemporaryKeys(why string) int {
	n := 0
	for _, p := range c.providers {
		if v, ok := p.auth.(verifying); ok {
			n += v.Verifier().Keys().DropTemporaryKeys(why)
		}
	}
	return n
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
	reserved := identity.ReservedFrom(identity.Lookup(lookup), identity.DefaultServiceUser(identity.Lookup(lookup)))
	c := &Chain{privileged: privilegedAccounts(lookup), reserved: reserved, log: o.logger}
	seen := map[string]bool{}
	for _, name := range names {
		if seen[strings.ToLower(name)] {
			return nil, fmt.Errorf("auth: provider %q is listed twice", name)
		}
		seen[strings.ToLower(name)] = true
		a, ls, err := build(lookup, name, o, reserved)
		if err != nil {
			return nil, err
		}
		typ := strings.ToLower(get(lookup, "IRI_AUTH_"+name+"_TYPE"))
		c.providers = append(c.providers, provider{name: name, typ: typ, auth: a, links: ls})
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

func build(lookup Lookup, name string, o options, reserved identity.Reserved) (Issuing, LinkSettings, error) {
	k := &knobs{lookup: lookup, prefix: "IRI_AUTH_" + name + "_"}
	typ := strings.ToLower(k.require("TYPE"))
	issuer := k.require("ISSUER")
	auds := k.list("AUDIENCE")
	if len(auds) == 0 && typ != TypeHTCondorAPI {
		k.errs = append(k.errs, fmt.Errorf("%sAUDIENCE is required", k.prefix))
	}
	ls := linkSettings(k, name, typ, issuer)
	var links jwtauth.Links
	if ls.Enabled {
		links = o.links
		if links == nil {
			// Built without a link store (a command that only reads the
			// settings): no identity maps through links.
			links = noLinks{}
		}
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
			ProjectMapFile:         k.str("PROJECT_MAP"),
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
		cfg.Links, cfg.CheckAccount = links, reserved.CheckAccount
		mc, hasMapping := mappingConfig(k, name, o, logger, amsc.ProjectClaim)
		if cfg.ProjectMapFile == "" && !hasMapping && !ls.Enabled {
			k.errs = append(k.errs, fmt.Errorf("%sPROJECT_MAP, %sMAPPING_URL or %sLINKS is required", k.prefix, k.prefix, k.prefix))
		}
		build = func() (Issuing, error) {
			if hasMapping {
				c, err := mapcallout.New(mc)
				if err != nil {
					return nil, fmt.Errorf("%sMAPPING_*: %w", k.prefix, err)
				}
				cfg.Callout = c
			}
			return amsc.New(cfg)
		}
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
			Mapfile:        k.str("MAPFILE"),
			MapfileMethod:  k.str("MAPFILE_METHOD"),
			HTTPClient:     client,
			Logger:         logger,
			Now:            o.now,
		}
		if lw := k.str("LEEWAY"); lw == "0" {
			cfg.Leeway = -1
		}
		cfg.Links, cfg.CheckAccount = links, reserved.CheckAccount
		mc, hasMapping := mappingConfig(k, name, o, logger)
		if cfg.Mapfile == "" && !hasMapping && !ls.Enabled {
			k.errs = append(k.errs, fmt.Errorf("%sMAPFILE, %sMAPPING_URL or %sLINKS is required", k.prefix, k.prefix, k.prefix))
		}
		build = func() (Issuing, error) {
			if hasMapping {
				c, err := mapcallout.New(mc)
				if err != nil {
					return nil, fmt.Errorf("%sMAPPING_*: %w", k.prefix, err)
				}
				cfg.Callout = c
			}
			return oidc.New(cfg)
		}
	case TypeHTCondorAPI:
		for _, suffix := range []string{"AUDIENCE", "MAPFILE", "MAPPING_URL", "PROJECT_MAP", "LINKS"} {
			if k.str(suffix) != "" {
				k.errs = append(k.errs, fmt.Errorf("%s%s: an htcondor_api provider logs browsers in and maps nothing", k.prefix, suffix))
			}
		}
		uid, whoami := get(lookup, "UID_DOMAIN"), k.str("WHOAMI_URL")
		build = func() (Issuing, error) {
			return htcapi.New(htcapi.Config{
				Name: name, Issuer: issuer, WhoamiURL: whoami, UIDDomain: uid,
				HTTPClient: client, Logger: logger, Now: o.now,
			})
		}
	case "":
	default:
		k.errs = append(k.errs, fmt.Errorf("%sTYPE: unknown type %q (want %s, %s or %s)",
			k.prefix, typ, TypeAmSCKeycard, TypeOIDC, TypeHTCondorAPI))
	}
	if len(k.errs) > 0 {
		return nil, ls, fmt.Errorf("auth: provider %q: %w", name, errors.Join(k.errs...))
	}
	a, err := build()
	if err != nil {
		return nil, ls, fmt.Errorf("auth: provider %q: %w", name, err)
	}
	return a, ls, nil
}

// noLinks maps nothing.
type noLinks struct{}

func (noLinks) LinkedUser(context.Context, string, string) (string, bool, error) {
	return "", false, nil
}

// linkSettings reads a provider's IRI_AUTH_<p>_LINK* knobs.
func linkSettings(k *knobs, name, typ, issuer string) LinkSettings {
	ls := LinkSettings{
		Provider: name, Type: typ, Issuer: issuer,
		Enabled:          k.boolean("LINKS", false),
		ClientID:         k.str("LINK_CLIENT_ID"),
		ClientSecretFile: k.str("LINK_CLIENT_SECRET_FILE"),
		MaxAge:           k.seconds("LINK_MAX_AGE"),
		RequireAuthTime:  k.boolean("LINK_REQUIRE_AUTH_TIME", true),
		TokenMaxAge:      k.seconds("LINK_TOKEN_MAX_AGE"),
		Audience:         k.str("LINK_AUDIENCE"),
		Leeway:           k.seconds("LEEWAY"),
	}
	if ls.MaxAge == 0 {
		ls.MaxAge = defaultLinkAge
	}
	if ls.TokenMaxAge == 0 {
		ls.TokenMaxAge = defaultLinkAge
	}
	if ls.Leeway == 0 && k.str("LEEWAY") != "0" {
		ls.Leeway = jwtauth.DefaultLeeway
	}
	if ls.ClientSecretFile != "" && ls.ClientID == "" {
		k.errs = append(k.errs, fmt.Errorf("%sLINK_CLIENT_SECRET_FILE is set but %sLINK_CLIENT_ID is not", k.prefix, k.prefix))
	}
	return ls
}

// LinkSettings returns the named provider's linking knobs.
func (c *Chain) LinkSettings(name string) (LinkSettings, bool) {
	for _, p := range c.providers {
		if strings.EqualFold(p.name, name) {
			return p.links, true
		}
	}
	return LinkSettings{}, false
}

// Linkable lists the providers with IRI_AUTH_<p>_LINKS = true, in order.
func (c *Chain) Linkable() []LinkSettings {
	var out []LinkSettings
	for _, p := range c.providers {
		if p.links.Enabled {
			out = append(out, p.links)
		}
	}
	return out
}

// Reserved returns the accounts no login, link or mapping service answer
// may name.
func (c *Chain) Reserved() identity.Reserved { return c.reserved }

// LinkProver verifies proofs of an identity for linking: oidc and
// amsc_keycard providers implement it.
type LinkProver interface {
	Issuing
	// VerifyProof verifies a token as the provider verifies a bearer
	// token, with audiences as the accepted aud values; it maps nothing.
	VerifyProof(ctx context.Context, raw string, audiences []string) (jwtauth.Claims, error)
	// ProofVerifier is a verifier over the provider's keys accepting
	// audiences (for a browser link's ID token).
	ProofVerifier(audiences []string) (*jwtauth.Verifier, error)
	// Audiences are the provider's accepted aud values.
	Audiences() []string
	Discovery(ctx context.Context) (jwtauth.Discovery, error)
	HasDiscovery() bool
	HTTPClient() *http.Client
}

// Prover returns the named provider as a LinkProver.
func (c *Chain) Prover(name string) (LinkProver, bool) {
	a, ok := c.Provider(name)
	if !ok {
		return nil, false
	}
	lp, ok := a.(LinkProver)
	return lp, ok
}

// mappingConfig reads the MAPPING_* knobs. Every one is read whether or
// not MAPPING_URL is set, and setting any without it is an error. The
// claims in always are sent whatever MAPPING_CLAIMS lists.
func mappingConfig(k *knobs, name string, o options, logger *slog.Logger, always ...string) (mapcallout.Config, bool) {
	claims := k.list("MAPPING_CLAIMS")
	for _, c := range always {
		if !slices.Contains(claims, c) {
			claims = append(claims, c)
		}
	}
	cfg := mapcallout.Config{
		Provider:         name,
		URL:              k.str("MAPPING_URL"),
		TokenFile:        k.str("MAPPING_TOKEN_FILE"),
		Claims:           claims,
		Timeout:          k.seconds("MAPPING_TIMEOUT"),
		CacheTTL:         k.seconds("MAPPING_CACHE_TTL"),
		NegativeCacheTTL: k.seconds("MAPPING_NEGATIVE_CACHE_TTL"),
		HTTPClient:       o.client,
		Logger:           logger,
		Now:              o.now,
	}
	caFile := k.str("MAPPING_CA_FILE")
	if k.str("MAPPING_CACHE_TTL") == "0" {
		cfg.CacheTTL = -1
	}
	if k.str("MAPPING_NEGATIVE_CACHE_TTL") == "0" {
		cfg.NegativeCacheTTL = -1
	}
	if cfg.URL == "" {
		for _, suffix := range []string{"MAPPING_TOKEN_FILE", "MAPPING_CLAIMS", "MAPPING_TIMEOUT",
			"MAPPING_CACHE_TTL", "MAPPING_NEGATIVE_CACHE_TTL", "MAPPING_CA_FILE"} {
			if k.str(suffix) != "" {
				k.errs = append(k.errs, fmt.Errorf("%s%s is set but %sMAPPING_URL is not", k.prefix, suffix, k.prefix))
			}
		}
		return cfg, false
	}
	if cfg.HTTPClient == nil {
		timeout := cfg.Timeout
		if timeout == 0 {
			timeout = mapcallout.DefaultTimeout
		}
		c, err := jwtauth.HTTPClient(caFile, timeout)
		if err != nil {
			k.errs = append(k.errs, fmt.Errorf("%sMAPPING_CA_FILE: %w", k.prefix, err))
		}
		cfg.HTTPClient = c
	}
	return cfg, true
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
