// Package amsc authenticates AmSC Keycards: bearer JWTs issued by the
// American Science Cloud identity provider. It follows the IRI reference
// implementation's checks:
//
//  1. the signature verifies against the issuer's JWKS, with an
//     asymmetric algorithm from an allow-list; iss is the configured
//     issuer; exp is present and not past; nbf and iat are not in the
//     future (all with a small leeway);
//  2. aud is an exact match: non-empty, and every value in it is one of
//     the configured audiences;
//  3. sub and amsc_project_context are present;
//  4. the token's (iss, jti) is not listed in the AmSC revocation DNSBL
//     (on by default; a token without jti is refused while it is on);
//  5. optionally, the issuer's userinfo endpoint still accepts the token;
//  6. amsc_project_context maps to a local user through the project
//     mapping file, and the entry's allowed_sub, if any, lists the sub;
//     when the project is not in the file, or there is no file, the
//     mapping service (package mapcallout) is asked, with the project
//     among the claims it is sent. A project in the file whose
//     allowed_sub does not list the sub is refused without asking.
//
// The revocation lookup is made only after the signature verifies.
package amsc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/bbockelm/htcondor-iri/auth/jwtauth"
	"github.com/bbockelm/htcondor-iri/auth/mapcallout"
	"github.com/bbockelm/htcondor-iri/internal/reload"
	"github.com/bbockelm/htcondor-iri/principal"
)

// ProjectClaim is the claim carrying the caller's active AmSC project.
const ProjectClaim = "amsc_project_context"

// Defaults.
const (
	DefaultRevocationTimeout = 2 * time.Second
	DefaultHTTPTimeout       = 5 * time.Second
)

// Errors for refused tokens, beyond those of the jwtauth checks.
var (
	ErrMissingClaim    = errors.New("AmSC token is missing a required claim")
	ErrUserinfoRefused = errors.New("AmSC userinfo check refused the token")
)

// Config configures an Authenticator.
type Config struct {
	// Name is the provider name, reported as Principal.Provider.
	Name string
	// Issuer is the expected iss.
	Issuer string
	// Audiences are the accepted aud values (exact match, see package doc).
	Audiences []string
	// DiscoveryURL is the OIDC discovery document. When both it and
	// JWKSURL are empty, Issuer + "/.well-known/openid-configuration".
	DiscoveryURL string
	// JWKSURL overrides the discovery document's jwks_uri.
	JWKSURL string
	// Algorithms is the accepted signing algorithm list; see
	// jwtauth.Config.Algorithms.
	Algorithms []string
	// Leeway is the clock-skew allowance (zero: 30 s).
	Leeway time.Duration
	// JWKSCacheTTL and JWKSMinRefresh: see jwtauth.KeySourceConfig.
	JWKSCacheTTL   time.Duration
	JWKSMinRefresh time.Duration

	// ProjectMapFile is the project mapping file (see LoadProjectMap). It
	// is reread when it changes.
	ProjectMapFile string
	// Callout is the mapping service, asked when the project mapping file
	// does not list the project. At least one of ProjectMapFile, Links
	// and Callout is required. Configure it to send ProjectClaim (FromConfig
	// in package auth always does).
	Callout *mapcallout.Client
	// Links, when set, maps identities users linked to their accounts,
	// whatever the Keycard's project: looked up for a project the
	// project mapping file does not list, before the mapping service.
	Links jwtauth.Links
	// CheckAccount, when set, refuses an account a link or the mapping
	// service names (not a plain name, or a reserved account).
	CheckAccount func(user string) error

	// DisableRevocationCheck turns the DNSBL lookup off.
	DisableRevocationCheck bool
	// RevocationZone defaults to DefaultRevocationZone.
	RevocationZone string
	// RevocationTimeout bounds one lookup (zero: 2 s).
	RevocationTimeout time.Duration
	// Resolver answers the lookups; nil means net.DefaultResolver.
	Resolver Resolver
	// RevocationFailOpen accepts a token when the lookup fails for a reason
	// other than "not listed" (timeout, SERVFAIL, no reachable server),
	// logging a warning. This is the reference implementation's behavior
	// (and RIG's): the DNSBL is a kill switch on top of short token
	// lifetimes, so a DNS outage must not deny every request. When false,
	// such a token is refused. A listed token is always refused.
	RevocationFailOpen bool

	// UserinfoCheck calls the userinfo endpoint with the caller's token on
	// every request and refuses the token unless it answers 200. This
	// check fails closed.
	UserinfoCheck bool
	// UserinfoURL overrides the discovery document's userinfo_endpoint.
	UserinfoURL string

	// HTTPClient fetches discovery, JWKS and userinfo. Nil means a client
	// with a 5 s timeout that trusts the system roots.
	HTTPClient *http.Client
	Logger     *slog.Logger
	Now        func() time.Time
}

// Authenticator verifies AmSC Keycards.
type Authenticator struct {
	cfg      Config
	log      *slog.Logger
	keys     *jwtauth.KeySource
	verifier *jwtauth.Verifier
	projects *reload.File[ProjectMap] // nil: no project mapping file
}

// New returns an Authenticator. It reads the project mapping file now and
// fails if it is missing or invalid; it contacts neither the issuer nor
// the mapping service.
func New(cfg Config) (*Authenticator, error) {
	if cfg.Issuer == "" {
		return nil, errors.New("amsc: issuer is required")
	}
	if len(cfg.Audiences) == 0 {
		return nil, errors.New("amsc: at least one audience is required")
	}
	if cfg.ProjectMapFile == "" && cfg.Callout == nil && cfg.Links == nil {
		return nil, errors.New("amsc: a project mapping file, a mapping URL or links are required")
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: DefaultHTTPTimeout}
	}
	if cfg.RevocationZone == "" {
		cfg.RevocationZone = DefaultRevocationZone
	}
	if cfg.RevocationTimeout <= 0 {
		cfg.RevocationTimeout = DefaultRevocationTimeout
	}
	if cfg.Resolver == nil {
		cfg.Resolver = net.DefaultResolver
	}
	if cfg.DiscoveryURL == "" && cfg.JWKSURL == "" {
		cfg.DiscoveryURL = strings.TrimRight(cfg.Issuer, "/") + "/.well-known/openid-configuration"
	}
	if cfg.UserinfoCheck && cfg.UserinfoURL == "" && cfg.DiscoveryURL == "" {
		return nil, errors.New("amsc: the userinfo check needs a userinfo URL or a discovery URL")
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
		return nil, fmt.Errorf("amsc: %w", err)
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
		return nil, fmt.Errorf("amsc: %w", err)
	}
	a := &Authenticator{cfg: cfg, log: cfg.Logger, keys: keys, verifier: v}
	if cfg.ProjectMapFile != "" {
		if a.projects, err = reload.New(cfg.ProjectMapFile, LoadProjectMap); err != nil {
			return nil, fmt.Errorf("amsc: project mapping: %w", err)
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
	sub, _ := claims.String("sub")
	if sub == "" {
		return principal.Principal{}, fmt.Errorf("%w: sub", ErrMissingClaim)
	}
	project, _ := claims.String(ProjectClaim)
	if project == "" {
		return principal.Principal{}, fmt.Errorf("%w: %s", ErrMissingClaim, ProjectClaim)
	}
	if err := a.checkToken(ctx, bearer, claims, sub); err != nil {
		return principal.Principal{}, err
	}
	user, err := a.mapUser(ctx, claims, project, sub)
	if err != nil {
		return principal.Principal{}, err
	}
	return principal.Principal{
		LocalUser: user,
		Provider:  a.cfg.Name,
		Issuer:    claims.Issuer,
		Subject:   sub,
		Project:   project,
		TestKey:   claims.TemporaryKey,
	}, nil
}

// checkToken runs the Keycard's own checks after its signature and
// claims: the revocation list, and the userinfo endpoint.
func (a *Authenticator) checkToken(ctx context.Context, bearer string, claims jwtauth.Claims, sub string) error {
	if !a.cfg.DisableRevocationCheck {
		if err := a.checkRevocation(ctx, claims.Issuer, claims.ID, sub); err != nil {
			return err
		}
	}
	// The issuer never saw a token signed with a temporary key, so its
	// userinfo endpoint cannot vouch for it.
	if a.cfg.UserinfoCheck && claims.TemporaryKey == "" {
		if err := a.checkUserinfo(ctx, bearer); err != nil {
			return err
		}
	}
	return nil
}

// Verifier returns the token verifier, whose key source takes temporary
// keys.
func (a *Authenticator) Verifier() *jwtauth.Verifier { return a.verifier }

// ErrTestKeyProof is returned for a proof token signed by a temporary
// (test) key.
var ErrTestKeyProof = errors.New("a token signed by a test key is not a proof of identity")

// VerifyProof verifies a Keycard offered as proof of an identity, to link
// it: exactly as a bearer Keycard (signature, issuer, lifetime, the
// revocation list and the userinfo check), with audiences as the accepted
// aud values, and not signed by a temporary key. It maps nothing; the
// project claim is not required.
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
		return claims, fmt.Errorf("%w: %s", ErrTestKeyProof, claims.TemporaryKey)
	}
	sub, _ := claims.String("sub")
	if sub == "" {
		return claims, fmt.Errorf("%w: sub", ErrMissingClaim)
	}
	return claims, a.checkToken(ctx, raw, claims, sub)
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

// Discovery returns the issuer's discovery document (empty when the
// provider is configured with a JWKS URL and no discovery URL).
func (a *Authenticator) Discovery(ctx context.Context) (jwtauth.Discovery, error) {
	return a.keys.Discovery(ctx)
}

// HasDiscovery reports whether the provider reads a discovery document.
func (a *Authenticator) HasDiscovery() bool { return a.cfg.DiscoveryURL != "" }

// HTTPClient returns the client the provider reaches its issuer with.
func (a *Authenticator) HTTPClient() *http.Client { return a.cfg.HTTPClient }

func (a *Authenticator) checkUserinfo(ctx context.Context, bearer string) error {
	url := a.cfg.UserinfoURL
	if url == "" {
		d, err := a.keys.Discovery(ctx)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrUserinfoRefused, err)
		}
		url = d.UserinfoEndpoint
	}
	if url == "" {
		return fmt.Errorf("%w: no userinfo endpoint", ErrUserinfoRefused)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUserinfoRefused, err)
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	resp, err := a.cfg.HTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUserinfoRefused, err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%w: status %d", ErrUserinfoRefused, resp.StatusCode)
	}
	return nil
}

// mapUser resolves the project in the project mapping file, then asks the
// mapping service for a project the file does not list.
func (a *Authenticator) mapUser(ctx context.Context, claims jwtauth.Claims, project, sub string) (string, error) {
	unmapped := fmt.Errorf("%w %q", ErrUnmappedProject, project)
	if a.projects != nil {
		table, err := a.projects.Get()
		if err != nil {
			a.log.Error("amsc: project mapping file unusable", "provider", a.cfg.Name, "error", err)
			return "", fmt.Errorf("amsc: project mapping: %w", err)
		}
		user, err := table.Resolve(project, sub)
		if err == nil {
			return user, nil
		}
		if !errors.Is(err, ErrUnmappedProject) {
			return "", err
		}
		unmapped = err
	}
	if a.cfg.Links != nil {
		user, ok, err := jwtauth.LinkedUser(ctx, a.cfg.Links, claims.Issuer, sub, a.cfg.CheckAccount)
		if err != nil {
			return "", fmt.Errorf("amsc: %w", err)
		}
		if ok {
			return user, nil
		}
	}
	if a.cfg.Callout != nil {
		user, ok, err := a.cfg.Callout.Map(ctx, claims.Issuer, sub, claims.Raw)
		if err != nil {
			return "", fmt.Errorf("amsc: %w", err)
		}
		if ok {
			if a.cfg.CheckAccount != nil {
				if err := a.cfg.CheckAccount(user); err != nil {
					return "", fmt.Errorf("%w: the mapping service named %w", ErrUnmappedProject, err)
				}
			}
			return user, nil
		}
	}
	return "", unmapped
}
