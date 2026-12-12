// Package oidc authenticates bearer JWTs from any OIDC issuer and maps
// them to local users with an HTCondor mapfile, a mapping service
// (package mapcallout), or both.
//
// A token is accepted when its signature verifies against the issuer's
// JWKS with an asymmetric algorithm from an allow-list, iss is the
// configured issuer, aud is an exact match (non-empty, and every value in
// it is a configured audience), exp is present and not past, nbf and iat
// are not in the future (with a small leeway), sub is present, and the
// identity maps to a non-empty user: the mapfile is looked up first, under
// the configured method (SCITOKENS by default, the form HTCondor uses for
// SciTokens) with the principal "<iss>,<sub>"; when it has no match, or
// there is no mapfile, the mapping service is asked. An unreadable
// mapfile or a failed mapping request refuses the token.
//
// A mapfile line looks like
//
//	SCITOKENS /^https:\/\/cilogon\.org,http:\/\/cilogon\.org\/serverA\/users\/(\d+)$/ user\1
//	SCITOKENS "https://cilogon.org,http://cilogon.org/serverA/users/1234" alice
package oidc

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/htcondor/golang-htcondor/mapfile"

	"github.com/bbockelm/htcondor-iri/auth/jwtauth"
	"github.com/bbockelm/htcondor-iri/auth/mapcallout"
	"github.com/bbockelm/htcondor-iri/internal/reload"
	"github.com/bbockelm/htcondor-iri/principal"
)

// DefaultMapfileMethod is the mapfile method looked up.
const DefaultMapfileMethod = "SCITOKENS"

// Errors for refused tokens, beyond those of the jwtauth checks.
var (
	ErrMissingSubject = errors.New("token has no sub claim")
	ErrUnmapped       = errors.New("token identity maps to no local user")
)

// Config configures an Authenticator.
type Config struct {
	// Name is the provider name, reported as Principal.Provider.
	Name string
	// Issuer is the expected iss.
	Issuer string
	// Audiences are the accepted aud values (exact match).
	Audiences []string
	// DiscoveryURL defaults to Issuer + "/.well-known/openid-configuration"
	// when JWKSURL is also empty.
	DiscoveryURL string
	JWKSURL      string
	Algorithms   []string
	// Leeway is the clock-skew allowance (zero: 30 s).
	Leeway         time.Duration
	JWKSCacheTTL   time.Duration
	JWKSMinRefresh time.Duration

	// Mapfile is an HTCondor mapfile. It is reread when it changes (an
	// @include'd file's change is seen only when the top file changes).
	Mapfile string
	// MapfileMethod is the method column to look up (default SCITOKENS).
	MapfileMethod string
	// Callout is the mapping service, asked when the mapfile has no
	// match. At least one of Mapfile, Links and Callout is required.
	Callout *mapcallout.Client
	// Links, when set, maps identities users linked to their accounts:
	// looked up after the mapfile and before the mapping service.
	Links jwtauth.Links
	// CheckAccount, when set, refuses an account a link or the mapping
	// service names (not a plain name, or a reserved account).
	CheckAccount func(user string) error

	HTTPClient *http.Client
	Logger     *slog.Logger
	Now        func() time.Time
}

// Authenticator verifies OIDC bearer JWTs.
type Authenticator struct {
	cfg      Config
	keys     *jwtauth.KeySource
	verifier *jwtauth.Verifier
	mapfile  *reload.File[*mapfile.MapFile] // nil: no mapfile
}

// New returns an Authenticator. It reads the mapfile now and fails if it
// is missing or invalid; it contacts neither the issuer nor the mapping
// service.
func New(cfg Config) (*Authenticator, error) {
	if cfg.Issuer == "" {
		return nil, errors.New("oidc: issuer is required")
	}
	if len(cfg.Audiences) == 0 {
		return nil, errors.New("oidc: at least one audience is required")
	}
	if cfg.Mapfile == "" && cfg.Callout == nil && cfg.Links == nil {
		return nil, errors.New("oidc: a mapfile, a mapping URL or links are required")
	}
	if cfg.MapfileMethod == "" {
		cfg.MapfileMethod = DefaultMapfileMethod
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 5 * time.Second}
	}
	if cfg.DiscoveryURL == "" && cfg.JWKSURL == "" {
		cfg.DiscoveryURL = strings.TrimRight(cfg.Issuer, "/") + "/.well-known/openid-configuration"
	}
	keys, err := jwtauth.NewKeySource(jwtauth.KeySourceConfig{
		DiscoveryURL:       cfg.DiscoveryURL,
		JWKSURL:            cfg.JWKSURL,
		Client:             cfg.HTTPClient,
		CacheTTL:           cfg.JWKSCacheTTL,
		MinRefreshInterval: cfg.JWKSMinRefresh,
		Now:                cfg.Now,
		Logger:             cfg.Logger,
	})
	if err != nil {
		return nil, fmt.Errorf("oidc: %w", err)
	}
	v, err := jwtauth.New(jwtauth.Config{
		Issuer:     cfg.Issuer,
		Audiences:  cfg.Audiences,
		Algorithms: cfg.Algorithms,
		Leeway:     cfg.Leeway,
		Keys:       keys,
		Now:        cfg.Now,
	})
	if err != nil {
		return nil, fmt.Errorf("oidc: %w", err)
	}
	a := &Authenticator{cfg: cfg, keys: keys, verifier: v}
	if cfg.Mapfile != "" {
		if a.mapfile, err = reload.New(cfg.Mapfile, mapfile.Load); err != nil {
			return nil, fmt.Errorf("oidc: mapfile: %w", err)
		}
	}
	return a, nil
}

// Issuer returns the configured issuer.
func (a *Authenticator) Issuer() string { return a.cfg.Issuer }

// Authenticate verifies bearer and maps it to a local user.
func (a *Authenticator) Authenticate(ctx context.Context, bearer string) (principal.Principal, error) {
	claims, err := a.verifier.Verify(ctx, bearer)
	if err != nil {
		return principal.Principal{}, err
	}
	return a.mapClaims(ctx, claims)
}

// mapClaims maps verified claims to a local user: the mapfile, then the
// mapping service.
func (a *Authenticator) mapClaims(ctx context.Context, claims jwtauth.Claims) (principal.Principal, error) {
	sub, _ := claims.String("sub")
	if sub == "" {
		return principal.Principal{}, ErrMissingSubject
	}
	user, err := a.mapUser(ctx, claims, sub)
	if err != nil {
		return principal.Principal{}, err
	}
	return principal.Principal{
		LocalUser: user,
		Provider:  a.cfg.Name,
		Issuer:    claims.Issuer,
		Subject:   sub,
		TestKey:   claims.TemporaryKey,
	}, nil
}

// Remap maps an identity this provider verified earlier (a web login's
// issuer and subject) again, through the mapfile and then the mapping
// service, as a token with that iss and sub would be. claims are the
// login's mapping claims (VerifyLogin), sent to the service as they were
// at login. It returns ErrUnmapped when the identity maps to no account
// now.
func (a *Authenticator) Remap(ctx context.Context, issuer, subject string, claims map[string]any) (string, error) {
	if subject == "" {
		return "", ErrMissingSubject
	}
	raw := map[string]any{}
	for k, v := range claims {
		raw[k] = v
	}
	raw["iss"], raw["sub"] = issuer, subject
	return a.mapUser(ctx, jwtauth.Claims{Issuer: issuer, Subject: subject, Raw: raw}, subject)
}

// Verifier returns the token verifier, whose key source takes temporary
// keys.
func (a *Authenticator) Verifier() *jwtauth.Verifier { return a.verifier }

// Discovery returns the issuer's discovery document (empty when the
// provider is configured with a JWKS URL and no discovery URL).
func (a *Authenticator) Discovery(ctx context.Context) (jwtauth.Discovery, error) {
	return a.keys.Discovery(ctx)
}

// HasDiscovery reports whether the provider reads a discovery document
// (and so can name authorization and token endpoints): not when only
// JWKS_URL is configured.
func (a *Authenticator) HasDiscovery() bool { return a.cfg.DiscoveryURL != "" }

// DiscoveryURL is the discovery document's URL, "" when there is none.
func (a *Authenticator) DiscoveryURL() string { return a.cfg.DiscoveryURL }

// HTTPClient returns the client the provider reaches its issuer with.
func (a *Authenticator) HTTPClient() *http.Client { return a.cfg.HTTPClient }

// IDTokens verifies OpenID Connect ID tokens issued to one client of the
// provider's issuer, and maps them like bearer tokens.
type IDTokens struct {
	a        *Authenticator
	clientID string
	verifier *jwtauth.Verifier
}

// ErrTestKeyLogin is returned for an ID token signed by a temporary
// (test) key.
var ErrTestKeyLogin = errors.New("an ID token signed by a test key is not accepted for login")

// ErrNonce is returned for an ID token whose nonce is not the one the
// login sent.
var ErrNonce = errors.New("ID token nonce does not match the login")

// IDTokens returns a verifier of ID tokens whose audience is clientID. It
// shares the provider's keys, algorithms and mapfile; only the accepted
// audience differs.
func (a *Authenticator) IDTokens(clientID string) (*IDTokens, error) {
	if clientID == "" {
		return nil, errors.New("oidc: a client id is required")
	}
	v, err := jwtauth.New(jwtauth.Config{
		Issuer:     a.cfg.Issuer,
		Audiences:  []string{clientID},
		Algorithms: a.cfg.Algorithms,
		Leeway:     a.cfg.Leeway,
		Keys:       a.keys,
		Now:        a.cfg.Now,
	})
	if err != nil {
		return nil, fmt.Errorf("oidc: %w", err)
	}
	return &IDTokens{a: a, clientID: clientID, verifier: v}, nil
}

// Verify checks an ID token: signature, iss, aud (exactly the client id),
// exp, nbf and iat as for bearer tokens, azp when present, and that its
// nonce is nonce. It then maps the identity to a local user.
func (t *IDTokens) Verify(ctx context.Context, raw, nonce string) (principal.Principal, error) {
	p, _, err := t.VerifyLogin(ctx, raw, nonce)
	return p, err
}

// VerifyLogin is Verify that also returns the claims the provider's
// mapping service is sent (MAPPING_CLAIMS; empty without a service), for
// mapping the login again later with Remap.
func (t *IDTokens) VerifyLogin(ctx context.Context, raw, nonce string) (principal.Principal, map[string]any, error) {
	p, claims, err := t.verifyLogin(ctx, raw, nonce)
	if err != nil {
		return p, nil, err
	}
	return p, t.a.MappingClaims(claims.Raw), nil
}

func (t *IDTokens) verifyLogin(ctx context.Context, raw, nonce string) (principal.Principal, jwtauth.Claims, error) {
	claims, err := t.verifier.Verify(ctx, raw)
	if err != nil {
		return principal.Principal{}, claims, err
	}
	if claims.TemporaryKey != "" {
		// Test keys sign bearer tokens for the API only, never a login.
		return principal.Principal{}, claims, fmt.Errorf("%w: signed by test key %s", ErrTestKeyLogin, claims.TemporaryKey)
	}
	if azp, ok := claims.String("azp"); ok && azp != t.clientID {
		return principal.Principal{}, claims, fmt.Errorf("%w: azp %q", jwtauth.ErrAudience, azp)
	}
	got, _ := claims.String("nonce")
	if nonce == "" || subtle.ConstantTimeCompare([]byte(got), []byte(nonce)) != 1 {
		return principal.Principal{}, claims, ErrNonce
	}
	p, err := t.a.mapClaims(ctx, claims)
	return p, claims, err
}

// MappingClaims returns the claims of raw the provider's mapping service
// is sent (MAPPING_CLAIMS), never nil.
func (a *Authenticator) MappingClaims(raw map[string]any) map[string]any {
	if a.cfg.Callout == nil {
		return map[string]any{}
	}
	return a.cfg.Callout.Select(raw)
}

// mapUser looks the identity up in the mapfile, then asks the mapping
// service.
func (a *Authenticator) mapUser(ctx context.Context, claims jwtauth.Claims, sub string) (string, error) {
	if a.mapfile != nil {
		mf, err := a.mapfile.Get()
		if err != nil {
			a.cfg.Logger.Error("oidc: mapfile unusable", "provider", a.cfg.Name, "error", err)
			return "", fmt.Errorf("oidc: mapfile: %w", err)
		}
		if user, ok := mf.Map(a.cfg.MapfileMethod, claims.Issuer+","+sub); ok && user != "" {
			return user, nil
		}
	}
	if a.cfg.Links != nil {
		user, ok, err := jwtauth.LinkedUser(ctx, a.cfg.Links, claims.Issuer, sub, a.cfg.CheckAccount)
		if err != nil {
			return "", fmt.Errorf("oidc: %w", err)
		}
		if ok {
			return user, nil
		}
	}
	if a.cfg.Callout != nil {
		user, ok, err := a.cfg.Callout.Map(ctx, claims.Issuer, sub, claims.Raw)
		if err != nil {
			return "", fmt.Errorf("oidc: %w", err)
		}
		if ok {
			if a.cfg.CheckAccount != nil {
				if err := a.cfg.CheckAccount(user); err != nil {
					return "", fmt.Errorf("%w: the mapping service named %w", ErrUnmapped, err)
				}
			}
			return user, nil
		}
	}
	return "", fmt.Errorf("%w: %s,%s", ErrUnmapped, claims.Issuer, sub)
}

// VerifyProof verifies a token offered as proof of an identity, to link
// it: exactly as a bearer token (signature, issuer, lifetime), with
// audiences as the accepted aud values, and not signed by a temporary
// key. It maps nothing.
func (a *Authenticator) VerifyProof(ctx context.Context, raw string, audiences []string) (jwtauth.Claims, error) {
	v, err := a.ProofVerifier(audiences)
	if err != nil {
		return jwtauth.Claims{}, err
	}
	claims, err := v.Verify(ctx, raw)
	if err != nil {
		return claims, err
	}
	if claims.TemporaryKey != "" {
		return claims, fmt.Errorf("%w: signed by test key %s", ErrTestKeyLogin, claims.TemporaryKey)
	}
	if sub, _ := claims.String("sub"); sub == "" {
		return claims, ErrMissingSubject
	}
	return claims, nil
}

// ProofVerifier returns a verifier over the provider's keys and
// algorithms that accepts audiences.
func (a *Authenticator) ProofVerifier(audiences []string) (*jwtauth.Verifier, error) {
	return jwtauth.New(jwtauth.Config{
		Issuer:     a.cfg.Issuer,
		Audiences:  audiences,
		Algorithms: a.cfg.Algorithms,
		Leeway:     a.cfg.Leeway,
		Keys:       a.keys,
		Now:        a.cfg.Now,
	})
}

// Audiences are the provider's accepted aud values.
func (a *Authenticator) Audiences() []string { return slices.Clone(a.cfg.Audiences) }
