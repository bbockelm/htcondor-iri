// Package oidc authenticates bearer JWTs from any OIDC issuer and maps
// them to local users with an HTCondor mapfile.
//
// A token is accepted when its signature verifies against the issuer's
// JWKS with an asymmetric algorithm from an allow-list, iss is the
// configured issuer, aud is an exact match (non-empty, and every value in
// it is a configured audience), exp is present and not past, nbf and iat
// are not in the future (with a small leeway), sub is present, and the
// mapfile maps "<iss>,<sub>" under the configured method (SCITOKENS by
// default, the form HTCondor uses for SciTokens) to a non-empty user.
//
// A mapfile line looks like
//
//	SCITOKENS /^https:\/\/cilogon\.org,http:\/\/cilogon\.org\/serverA\/users\/(\d+)$/ user\1
//	SCITOKENS "https://cilogon.org,http://cilogon.org/serverA/users/1234" alice
package oidc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/htcondor/golang-htcondor/mapfile"

	"github.com/bbockelm/htcondor-iri/auth/jwtauth"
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

	HTTPClient *http.Client
	Logger     *slog.Logger
	Now        func() time.Time
}

// Authenticator verifies OIDC bearer JWTs.
type Authenticator struct {
	cfg      Config
	verifier *jwtauth.Verifier
	mapfile  *reload.File[*mapfile.MapFile]
}

// New returns an Authenticator. It reads the mapfile now and fails if it
// is missing or invalid; it does not contact the issuer.
func New(cfg Config) (*Authenticator, error) {
	if cfg.Issuer == "" {
		return nil, errors.New("oidc: issuer is required")
	}
	if len(cfg.Audiences) == 0 {
		return nil, errors.New("oidc: at least one audience is required")
	}
	if cfg.Mapfile == "" {
		return nil, errors.New("oidc: a mapfile is required")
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
	mf, err := reload.New(cfg.Mapfile, mapfile.Load)
	if err != nil {
		return nil, fmt.Errorf("oidc: mapfile: %w", err)
	}
	return &Authenticator{cfg: cfg, verifier: v, mapfile: mf}, nil
}

// Issuer returns the configured issuer.
func (a *Authenticator) Issuer() string { return a.cfg.Issuer }

// Authenticate verifies bearer and maps it to a local user.
func (a *Authenticator) Authenticate(ctx context.Context, bearer string) (principal.Principal, error) {
	claims, err := a.verifier.Verify(ctx, bearer)
	if err != nil {
		return principal.Principal{}, err
	}
	sub, _ := claims.String("sub")
	if sub == "" {
		return principal.Principal{}, ErrMissingSubject
	}
	mf, err := a.mapfile.Get()
	if err != nil {
		a.cfg.Logger.Error("oidc: mapfile unusable", "provider", a.cfg.Name, "error", err)
		return principal.Principal{}, fmt.Errorf("oidc: mapfile: %w", err)
	}
	user, ok := mf.Map(a.cfg.MapfileMethod, claims.Issuer+","+sub)
	if !ok || user == "" {
		return principal.Principal{}, fmt.Errorf("%w: %s,%s", ErrUnmapped, claims.Issuer, sub)
	}
	return principal.Principal{
		LocalUser: user,
		Provider:  a.cfg.Name,
		Issuer:    claims.Issuer,
		Subject:   sub,
		TestKey:   claims.TemporaryKey,
	}, nil
}

// Verifier returns the token verifier, whose key source takes temporary
// keys.
func (a *Authenticator) Verifier() *jwtauth.Verifier { return a.verifier }
