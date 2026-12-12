package jwtauth

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/go-jose/go-jose/v4"
)

// Defaults for KeySourceConfig.
const (
	DefaultCacheTTL           = time.Hour
	DefaultMinRefreshInterval = 30 * time.Second
	maxDocumentBytes          = 1 << 20
)

// Discovery is the part of an OIDC discovery document the authenticators use.
type Discovery struct {
	Issuer           string   `json:"issuer"`
	JWKSURI          string   `json:"jwks_uri"`
	UserinfoEndpoint string   `json:"userinfo_endpoint"`
	SigningAlgs      []string `json:"id_token_signing_alg_values_supported"`
	// The endpoints of the authorization code flow, for browser login.
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	// SubjectTypes are the subject identifier types the issuer gives
	// (public, pairwise).
	SubjectTypes []string `json:"subject_types_supported"`
}

// KeySourceConfig configures a KeySource. Either JWKSURL or DiscoveryURL
// must be set; JWKSURL wins when both are.
type KeySourceConfig struct {
	DiscoveryURL string
	JWKSURL      string
	// Client fetches the documents. Nil means a client with a 5 s timeout.
	Client *http.Client
	// CacheTTL is how long the key set and discovery document are used
	// before they are fetched again. Zero means DefaultCacheTTL.
	CacheTTL time.Duration
	// MinRefreshInterval bounds how often a token with an unknown kid can
	// force a refetch. Zero means DefaultMinRefreshInterval.
	MinRefreshInterval time.Duration
	Now                func() time.Time
	Logger             *slog.Logger
}

// KeySource fetches and caches an issuer's JWKS. It is safe for concurrent
// use.
type KeySource struct {
	cfg KeySourceConfig

	// fetchMu serializes fetches so a burst of tokens with an unknown kid
	// makes one request, not one each.
	fetchMu sync.Mutex

	mu          sync.Mutex
	keys        []jose.JSONWebKey
	keysAt      time.Time // when keys were last fetched successfully
	lastAttempt time.Time // when a key fetch was last attempted
	disc        *Discovery
	discAt      time.Time
	discAttempt time.Time // when a discovery fetch was last attempted
	discErr     error     // the last discovery fetch's error, while none has succeeded
	keysErr     error     // the last key fetch's error, while none has succeeded

	// temp holds keys added at run time (AddTemporaryKey).
	temp temporaryKeys
}

// NewKeySource returns a KeySource. It does not fetch anything.
func NewKeySource(cfg KeySourceConfig) (*KeySource, error) {
	if cfg.JWKSURL == "" && cfg.DiscoveryURL == "" {
		return nil, errors.New("jwtauth: a JWKS URL or a discovery URL is required")
	}
	if cfg.Client == nil {
		cfg.Client = &http.Client{Timeout: 5 * time.Second}
	}
	if cfg.CacheTTL <= 0 {
		cfg.CacheTTL = DefaultCacheTTL
	}
	if cfg.MinRefreshInterval <= 0 {
		cfg.MinRefreshInterval = DefaultMinRefreshInterval
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	return &KeySource{cfg: cfg}, nil
}

// Discovery returns the issuer's discovery document, fetching it when the
// cached copy is older than the cache TTL. With no discovery URL
// configured it returns an empty document. A failed refetch keeps serving
// the previous document.
func (s *KeySource) Discovery(ctx context.Context) (Discovery, error) {
	if s.cfg.DiscoveryURL == "" {
		return Discovery{}, nil
	}
	now := s.cfg.Now()
	s.mu.Lock()
	tooSoon := !s.discAttempt.IsZero() && now.Sub(s.discAttempt) < s.cfg.MinRefreshInterval
	if s.disc != nil && (now.Sub(s.discAt) < s.cfg.CacheTTL || tooSoon) {
		// Fresh, or stale with a refetch attempted too recently: a
		// failing issuer is not asked again on every request.
		d := *s.disc
		s.mu.Unlock()
		return d, nil
	}
	if s.disc == nil && tooSoon && s.discErr != nil {
		err := s.discErr
		s.mu.Unlock()
		return Discovery{}, err
	}
	s.discAttempt = now
	s.mu.Unlock()

	var d Discovery
	err := s.getJSON(ctx, s.cfg.DiscoveryURL, &d)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		if s.disc != nil {
			s.cfg.Logger.Warn("jwtauth: discovery refetch failed; using the cached document",
				"url", s.cfg.DiscoveryURL, "error", err)
			return *s.disc, nil
		}
		s.discErr = fmt.Errorf("fetching discovery document %s: %w", s.cfg.DiscoveryURL, err)
		return Discovery{}, s.discErr
	}
	s.discErr = nil
	s.disc = &d
	s.discAt = now
	return d, nil
}

func (s *KeySource) jwksURL(ctx context.Context) (string, error) {
	if s.cfg.JWKSURL != "" {
		return s.cfg.JWKSURL, nil
	}
	d, err := s.Discovery(ctx)
	if err != nil {
		return "", err
	}
	if d.JWKSURI == "" {
		return "", fmt.Errorf("discovery document %s has no jwks_uri", s.cfg.DiscoveryURL)
	}
	return d.JWKSURI, nil
}

// refresh fetches the key set. force skips the TTL check but still obeys
// the minimum refresh interval.
func (s *KeySource) refresh(ctx context.Context, force bool) error {
	s.fetchMu.Lock()
	defer s.fetchMu.Unlock()

	now := s.cfg.Now()
	s.mu.Lock()
	have := s.keys != nil
	fresh := have && now.Sub(s.keysAt) < s.cfg.CacheTTL
	tooSoon := !s.lastAttempt.IsZero() && now.Sub(s.lastAttempt) < s.cfg.MinRefreshInterval
	if (fresh && !force) || (have && tooSoon) {
		s.mu.Unlock()
		return nil
	}
	if !have && tooSoon && s.keysErr != nil {
		// No key set yet and a fetch just failed: do not ask the
		// issuer again for every token that names it.
		err := s.keysErr
		s.mu.Unlock()
		return err
	}
	s.lastAttempt = now
	s.mu.Unlock()

	fail := func(err error) error {
		s.mu.Lock()
		if s.keys == nil {
			s.keysErr = err
		}
		s.mu.Unlock()
		return err
	}
	url, err := s.jwksURL(ctx)
	if err != nil {
		return fail(err)
	}
	var set jose.JSONWebKeySet
	if err := s.getJSON(ctx, url, &set); err != nil {
		return fail(fmt.Errorf("fetching JWKS %s: %w", url, err))
	}
	keys := make([]jose.JSONWebKey, 0, len(set.Keys))
	for _, k := range set.Keys {
		if k.Use != "" && k.Use != "sig" {
			continue
		}
		if !k.IsPublic() {
			k = k.Public()
		}
		if !k.Valid() || !isAsymmetricKey(k.Key) {
			continue
		}
		keys = append(keys, k)
	}
	s.mu.Lock()
	s.keys = keys
	s.keysAt = now
	s.keysErr = nil
	s.mu.Unlock()
	return nil
}

// candidates returns the cached keys that could have signed a token with
// this kid and alg.
func (s *KeySource) candidates(kid, alg string) []jose.JSONWebKey {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []jose.JSONWebKey
	for _, k := range s.keys {
		if kid != "" && k.KeyID != kid {
			continue
		}
		if k.Algorithm != "" && k.Algorithm != alg {
			continue
		}
		if !keyFitsAlg(k.Key, alg) {
			continue
		}
		out = append(out, k)
	}
	return out
}

// Keys returns the keys that may verify a token with this kid and alg.
// A kid naming a temporary key (AddTemporaryKey) that the issuer's cached
// key set does not hold gets that key alone, without asking the issuer. Otherwise it fetches the key set when the
// cache is empty or stale, and once more (rate-limited) when no cached key
// matches, so a key rotated in at the issuer is picked up without waiting
// for the TTL.
func (s *KeySource) Keys(ctx context.Context, kid, alg string) ([]jose.JSONWebKey, error) {
	keys, _, err := s.keysFor(ctx, kid, alg)
	return keys, err
}

// keysFor is Keys, also returning the temporary key when the token's kid
// names one.
func (s *KeySource) keysFor(ctx context.Context, kid, alg string) ([]jose.JSONWebKey, *TemporaryKey, error) {
	if k, ok := s.temporaryCandidate(kid, alg); ok {
		return []jose.JSONWebKey{k.Key}, &k, nil
	}
	keys, err := s.issuerKeys(ctx, kid, alg)
	return keys, nil, err
}

// issuerKeys returns the issuer's published keys for kid and alg.
func (s *KeySource) issuerKeys(ctx context.Context, kid, alg string) ([]jose.JSONWebKey, error) {
	if err := s.refresh(ctx, false); err != nil {
		s.mu.Lock()
		have := s.keys != nil
		s.mu.Unlock()
		if !have {
			return nil, fmt.Errorf("%w: %v", ErrKeysUnusable, err)
		}
		s.cfg.Logger.Warn("jwtauth: JWKS refetch failed; using the cached key set", "error", err)
	}
	if c := s.candidates(kid, alg); len(c) > 0 {
		return c, nil
	}
	if err := s.refresh(ctx, true); err != nil {
		s.cfg.Logger.Warn("jwtauth: JWKS refetch for an unknown kid failed", "kid", kid, "error", err)
	}
	if c := s.candidates(kid, alg); len(c) > 0 {
		return c, nil
	}
	return nil, fmt.Errorf("%w: kid %q alg %s", ErrUnknownKey, kid, alg)
}

func (s *KeySource) getJSON(ctx context.Context, url string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := s.cfg.Client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxDocumentBytes))
	if err != nil {
		return err
	}
	return json.Unmarshal(body, out)
}

func isAsymmetricKey(k any) bool {
	switch k.(type) {
	case *rsa.PublicKey, *ecdsa.PublicKey, ed25519.PublicKey:
		return true
	}
	return false
}

// keyFitsAlg reports whether a public key can verify alg.
func keyFitsAlg(k any, alg string) bool {
	switch key := k.(type) {
	case *rsa.PublicKey:
		return strings.HasPrefix(alg, "RS") || strings.HasPrefix(alg, "PS")
	case *ecdsa.PublicKey:
		switch alg {
		case "ES256":
			return key.Curve == elliptic.P256()
		case "ES384":
			return key.Curve == elliptic.P384()
		case "ES512":
			return key.Curve == elliptic.P521()
		}
	case ed25519.PublicKey:
		return alg == "EdDSA"
	}
	return false
}
