package jwtauth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

// AsymmetricAlgorithms are the only algorithms a Verifier can be configured
// to accept. "none" and the HMAC family are never accepted: an HMAC key
// would have to be shared with the issuer, and accepting HS256 against a
// published RSA key lets anyone holding the public key forge tokens.
var AsymmetricAlgorithms = []string{
	"RS256", "RS384", "RS512",
	"PS256", "PS384", "PS512",
	"ES256", "ES384", "ES512",
	"EdDSA",
}

// DefaultAlgorithms is used when neither the configuration nor the
// issuer's discovery document names usable algorithms.
var DefaultAlgorithms = []string{"RS256", "ES256", "RS384", "RS512", "ES384", "ES512"}

// DefaultLeeway is the clock-skew allowance on exp, nbf and iat.
const DefaultLeeway = 30 * time.Second

// Config configures a Verifier.
type Config struct {
	// Issuer is compared with iss exactly.
	Issuer string
	// Audiences is the set of aud values this service answers to. A token
	// is accepted only if its aud is non-empty and every value in it is in
	// this set: a token that also names another service is refused.
	Audiences []string
	// Algorithms, when set, is the accepted list; it must be a subset of
	// AsymmetricAlgorithms. When empty, the discovery document's
	// id_token_signing_alg_values_supported (filtered to
	// AsymmetricAlgorithms) is used, then DefaultAlgorithms.
	Algorithms []string
	// Leeway is the clock-skew allowance. Zero means DefaultLeeway;
	// negative means none.
	Leeway time.Duration
	Keys   *KeySource
	Now    func() time.Time
}

// Verifier checks bearer JWTs.
type Verifier struct {
	cfg Config
}

// Claims is a verified token's payload.
type Claims struct {
	Issuer   string
	Subject  string
	Audience []string
	ID       string // jti
	// Raw is the whole payload, as decoded by encoding/json.
	Raw map[string]any
	// TemporaryKey is the kid of the temporary key (KeySource.AddTemporaryKey)
	// that verified the token, or "" when the issuer's own key did.
	TemporaryKey string
}

// String returns the claim name as a string, and whether it was one.
func (c Claims) String(name string) (string, bool) {
	s, ok := c.Raw[name].(string)
	return s, ok
}

// New returns a Verifier.
func New(cfg Config) (*Verifier, error) {
	if cfg.Issuer == "" {
		return nil, errors.New("jwtauth: issuer is required")
	}
	if len(cfg.Audiences) == 0 {
		return nil, errors.New("jwtauth: at least one audience is required")
	}
	if cfg.Keys == nil {
		return nil, errors.New("jwtauth: a key source is required")
	}
	for _, a := range cfg.Algorithms {
		if !slices.Contains(AsymmetricAlgorithms, a) {
			return nil, fmt.Errorf("jwtauth: algorithm %q is not allowed (allowed: %s)",
				a, strings.Join(AsymmetricAlgorithms, ", "))
		}
	}
	if cfg.Leeway == 0 {
		cfg.Leeway = DefaultLeeway
	} else if cfg.Leeway < 0 {
		cfg.Leeway = 0
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Verifier{cfg: cfg}, nil
}

// Issuer returns the configured issuer.
func (v *Verifier) Issuer() string { return v.cfg.Issuer }

// Keys returns the verifier's key source.
func (v *Verifier) Keys() *KeySource { return v.cfg.Keys }

// Audiences returns the accepted aud values.
func (v *Verifier) Audiences() []string { return slices.Clone(v.cfg.Audiences) }

// Algorithms returns the accepted signing algorithms: the configured list,
// else the discovery document's asymmetric ones, else DefaultAlgorithms.
func (v *Verifier) Algorithms(ctx context.Context) []string { return slices.Clone(v.algorithms(ctx)) }

// algorithms returns the accepted algorithm list.
func (v *Verifier) algorithms(ctx context.Context) []string {
	if len(v.cfg.Algorithms) > 0 {
		return v.cfg.Algorithms
	}
	d, err := v.cfg.Keys.Discovery(ctx)
	if err == nil {
		var algs []string
		for _, a := range d.SigningAlgs {
			if slices.Contains(AsymmetricAlgorithms, a) {
				algs = append(algs, a)
			}
		}
		if len(algs) > 0 {
			return algs
		}
	}
	return DefaultAlgorithms
}

type header struct {
	Alg string `json:"alg"`
	Kid string `json:"kid"`
}

// PeekIssuer returns the iss claim of a token without verifying anything.
// It is only for choosing which authenticator should verify the token.
func PeekIssuer(raw string) (string, error) {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return "", ErrMalformed
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", ErrMalformed
	}
	var p struct {
		Iss string `json:"iss"`
	}
	if err := json.Unmarshal(b, &p); err != nil {
		return "", ErrMalformed
	}
	return p.Iss, nil
}

// Verify checks raw and returns its claims.
func (v *Verifier) Verify(ctx context.Context, raw string) (Claims, error) {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return Claims{}, ErrMalformed
	}
	hb, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return Claims{}, ErrMalformed
	}
	var h header
	if err := json.Unmarshal(hb, &h); err != nil {
		return Claims{}, ErrMalformed
	}
	algs := v.algorithms(ctx)
	if !slices.Contains(algs, h.Alg) || !slices.Contains(AsymmetricAlgorithms, h.Alg) {
		return Claims{}, fmt.Errorf("%w: %q", ErrAlgorithm, h.Alg)
	}
	sigAlgs := make([]jose.SignatureAlgorithm, len(algs))
	for i, a := range algs {
		sigAlgs[i] = jose.SignatureAlgorithm(a)
	}
	tok, err := jwt.ParseSigned(raw, sigAlgs)
	if err != nil {
		return Claims{}, fmt.Errorf("%w: %v", ErrMalformed, err)
	}

	keys, temporary, err := v.cfg.Keys.keysFor(ctx, h.Kid, h.Alg)
	if err != nil {
		return Claims{}, err
	}
	var payload json.RawMessage
	verified := false
	for _, k := range keys {
		if err := tok.Claims(k.Key, &payload); err == nil {
			verified = true
			break
		}
	}
	if !verified {
		return Claims{}, ErrSignature
	}
	var std jwt.Claims
	var all map[string]any
	if err := json.Unmarshal(payload, &std); err != nil {
		return Claims{}, fmt.Errorf("%w: %v", ErrMalformed, err)
	}
	if err := json.Unmarshal(payload, &all); err != nil {
		return Claims{}, fmt.Errorf("%w: %v", ErrMalformed, err)
	}

	if std.Issuer != v.cfg.Issuer {
		return Claims{}, fmt.Errorf("%w: %q", ErrIssuer, std.Issuer)
	}
	now := v.cfg.Now()
	leeway := v.cfg.Leeway
	if std.Expiry == nil {
		return Claims{}, ErrNoExpiry
	}
	if now.After(std.Expiry.Time().Add(leeway)) {
		return Claims{}, fmt.Errorf("%w at %s", ErrExpired, std.Expiry.Time().UTC().Format(time.RFC3339))
	}
	if std.NotBefore != nil && now.Add(leeway).Before(std.NotBefore.Time()) {
		return Claims{}, fmt.Errorf("%w until %s", ErrNotYetValid, std.NotBefore.Time().UTC().Format(time.RFC3339))
	}
	if std.IssuedAt != nil && now.Add(leeway).Before(std.IssuedAt.Time()) {
		return Claims{}, fmt.Errorf("%w: issued in the future", ErrNotYetValid)
	}
	if !audienceOK(std.Audience, v.cfg.Audiences) {
		return Claims{}, fmt.Errorf("%w: %q", ErrAudience, []string(std.Audience))
	}
	jti, _ := all["jti"].(string)
	c := Claims{
		Issuer:   std.Issuer,
		Subject:  std.Subject,
		Audience: []string(std.Audience),
		ID:       jti,
		Raw:      all,
	}
	if temporary != nil {
		if std.Subject != temporary.Subject {
			return Claims{}, fmt.Errorf("%w: %q", ErrTemporaryKeySubject, std.Subject)
		}
		c.TemporaryKey = h.Kid
	}
	return c, nil
}

// audienceOK reports whether aud is non-empty and contained in allowed.
func audienceOK(aud jwt.Audience, allowed []string) bool {
	if len(aud) == 0 {
		return false
	}
	for _, a := range aud {
		if !slices.Contains(allowed, a) {
			return false
		}
	}
	return true
}
