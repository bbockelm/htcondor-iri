// Package htcapi is the htcondor_api login provider: browsers log in with
// the site account through htcondor-api's OAuth2 authorization server. The
// authorization code is redeemed for an access token, which is used to ask
// htcondor-api's whoami who the user is. With the default identity scope
// the token is then revoked and nothing from htcondor-api is kept; with
// IRI_USER_CREDENTIALS = htcondor-api the grant is kept (package grant),
// and Refresh and RevokeRefresh serve it.
//
// The provider authenticates no bearer token: htcondor-api's tokens are
// opaque and are never accepted at the API.
package htcapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/bbockelm/htcondor-iri/principal"
)

// Errors.
var (
	// ErrLoginOnly: the provider authenticates no bearer token.
	ErrLoginOnly = errors.New("htcondor_api: a login provider; it accepts no bearer token")
	// ErrUnavailable: htcondor-api cannot be reached, or answered outside
	// its contract.
	ErrUnavailable = errors.New("htcondor-api cannot be reached")
	// ErrNotAuthenticated: whoami names nobody for the token.
	ErrNotAuthenticated = errors.New("htcondor-api's whoami names no user for the login")
	// ErrForeignDomain: whoami named a user of another UID_DOMAIN.
	ErrForeignDomain = errors.New("htcondor-api's whoami named a user of another domain")
)

// Defaults.
const (
	DefaultHTTPTimeout = 5 * time.Second
	// metadataTTL is how long the authorization server's metadata is kept.
	metadataTTL = time.Hour
	// maxBody bounds each of htcondor-api's answers.
	maxBody = 1 << 20
)

// Config configures a Provider.
type Config struct {
	// Name is the IRI_AUTH_PROVIDERS entry.
	Name string
	// Issuer is htcondor-api's OAuth2 issuer (HTTP_API_OAUTH2_ISSUER).
	Issuer string
	// MetadataURL defaults to <Issuer>/.well-known/oauth-authorization-server.
	MetadataURL string
	// WhoamiURL defaults to <Issuer>/api/v1/whoami.
	WhoamiURL string
	// UIDDomain is the schedd's UID_DOMAIN: a whoami user with "@" is
	// accepted only in this domain, and stripped of it.
	UIDDomain  string
	HTTPClient *http.Client
	Logger     *slog.Logger
	Now        func() time.Time
}

// Metadata are the authorization server's endpoints (RFC 8414).
type Metadata struct {
	Issuer                string `json:"issuer"`
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	RevocationEndpoint    string `json:"revocation_endpoint"`
}

// Provider is an htcondor_api login provider. It is safe for concurrent
// use.
type Provider struct {
	cfg Config

	mu       sync.Mutex
	meta     Metadata
	metaRead time.Time
}

// New returns a Provider; it contacts nothing.
func New(cfg Config) (*Provider, error) {
	if cfg.Issuer == "" {
		return nil, errors.New("htcondor_api: issuer is required")
	}
	u, err := url.Parse(cfg.Issuer)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return nil, fmt.Errorf("htcondor_api: issuer %q is not an http(s) URL", cfg.Issuer)
	}
	base := strings.TrimRight(cfg.Issuer, "/")
	if cfg.MetadataURL == "" {
		cfg.MetadataURL = base + "/.well-known/oauth-authorization-server"
	}
	if cfg.WhoamiURL == "" {
		cfg.WhoamiURL = base + "/api/v1/whoami"
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: DefaultHTTPTimeout}
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Provider{cfg: cfg}, nil
}

// Issuer returns the configured issuer.
func (p *Provider) Issuer() string { return p.cfg.Issuer }

// Name returns the provider's name.
func (p *Provider) Name() string { return p.cfg.Name }

// WhoamiURL returns the whoami endpoint.
func (p *Provider) WhoamiURL() string { return p.cfg.WhoamiURL }

// MetadataURL returns the authorization server metadata's URL.
func (p *Provider) MetadataURL() string { return p.cfg.MetadataURL }

// HTTPClient returns the client htcondor-api is reached with.
func (p *Provider) HTTPClient() *http.Client { return p.cfg.HTTPClient }

// Authenticate implements principal.Authenticator: every token is refused.
func (p *Provider) Authenticate(context.Context, string) (principal.Principal, error) {
	return principal.Principal{}, ErrLoginOnly
}

// Metadata returns the authorization server's metadata, read at most once
// an hour. It must name an authorization and a token endpoint.
func (p *Provider) Metadata(ctx context.Context) (Metadata, error) {
	now := p.cfg.Now()
	p.mu.Lock()
	if !p.metaRead.IsZero() && now.Sub(p.metaRead) < metadataTTL {
		m := p.meta
		p.mu.Unlock()
		return m, nil
	}
	p.mu.Unlock()
	var m Metadata
	if err := p.getJSON(ctx, p.cfg.MetadataURL, "", &m); err != nil {
		return Metadata{}, err
	}
	if m.AuthorizationEndpoint == "" || m.TokenEndpoint == "" {
		return Metadata{}, fmt.Errorf("%w: %s names no authorization_endpoint or token_endpoint", ErrUnavailable, p.cfg.MetadataURL)
	}
	p.mu.Lock()
	p.meta, p.metaRead = m, now
	p.mu.Unlock()
	return m, nil
}

// Whoami asks htcondor-api who the access token's user is and returns
// the local account: the answer must be 200 with authenticated true and
// a user; a user with "@" is accepted only in UIDDomain, and stripped.
func (p *Provider) Whoami(ctx context.Context, accessToken string) (string, error) {
	var w struct {
		Authenticated bool   `json:"authenticated"`
		User          string `json:"user"`
	}
	if err := p.getJSON(ctx, p.cfg.WhoamiURL, accessToken, &w); err != nil {
		return "", err
	}
	if !w.Authenticated || w.User == "" {
		return "", ErrNotAuthenticated
	}
	user := w.User
	if local, domain, ok := strings.Cut(user, "@"); ok {
		if p.cfg.UIDDomain == "" || !strings.EqualFold(domain, p.cfg.UIDDomain) {
			return "", fmt.Errorf("%w: %q", ErrForeignDomain, user)
		}
		user = local
	}
	return user, nil
}

// Revoke revokes access token token at the revocation endpoint (RFC
// 7009), as client clientID with secret (none for a public client). It is
// best effort: the error is for the log.
func (p *Provider) Revoke(ctx context.Context, token, clientID, secret string) error {
	return p.revoke(ctx, token, "access_token", clientID, secret)
}

// RevokeRefresh is Revoke for a refresh token; htcondor-api ends the
// whole grant.
func (p *Provider) RevokeRefresh(ctx context.Context, token, clientID, secret string) error {
	return p.revoke(ctx, token, "refresh_token", clientID, secret)
}

func (p *Provider) revoke(ctx context.Context, token, hint, clientID, secret string) error {
	m, err := p.Metadata(ctx)
	if err != nil {
		return err
	}
	endpoint := m.RevocationEndpoint
	if endpoint == "" {
		endpoint = strings.TrimRight(p.cfg.Issuer, "/") + "/oauth2/revoke"
	}
	form := url.Values{"token": {token}, "token_type_hint": {hint}}
	if secret == "" {
		form.Set("client_id", clientID)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if secret != "" {
		req.SetBasicAuth(url.QueryEscape(clientID), url.QueryEscape(secret))
	}
	resp, err := p.cfg.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxBody))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("revocation endpoint answered %s", resp.Status)
	}
	return nil
}

func (p *Provider) getJSON(ctx context.Context, u, bearer string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	req.Header.Set("Accept", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := p.cfg.HTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	if resp.StatusCode == http.StatusUnauthorized && bearer != "" {
		return ErrNotAuthenticated
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%w: %s answered %s", ErrUnavailable, u, resp.Status)
	}
	if err := json.Unmarshal(body, v); err != nil {
		return fmt.Errorf("%w: %s answered no JSON", ErrUnavailable, u)
	}
	return nil
}
