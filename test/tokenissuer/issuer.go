// Package tokenissuer is a test OIDC issuer. It serves a discovery
// document, a JWKS and a userinfo endpoint over HTTP(S), mints AmSC
// Keycard-shaped and generic JWTs, and can mint the bad tokens an
// authenticator must refuse (expired, not yet valid, wrong audience,
// alg none, HS256 keyed with the public key, unknown kid).
//
// In Go tests use Start. Out of process, use cmd/iri-test-issuer.
package tokenissuer

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

// Paths served by Handler.
const (
	DiscoveryPath = "/.well-known/openid-configuration"
	JWKSPath      = "/jwks"
	UserinfoPath  = "/userinfo"
	MintPath      = "/test/mint"
	RevokePath    = "/test/revoke"
)

// Issuer is a test OIDC issuer. Its methods are safe for concurrent use.
type Issuer struct {
	mu       sync.Mutex
	url      string
	keys     []jose.JSONWebKey // private keys; keys[active] signs
	active   int
	clock    func() time.Time
	userinfo map[string]bool // jti -> refused at userinfo
	dnsbl    *DNSBL
	seq      int
	grants   map[string]grant  // authorization code -> grant
	secrets  map[string]string // client id -> secret (confidential clients)
	// subjectClaims are extra ID token claims, by subject.
	subjectClaims map[string]map[string]any
}

// Options configures New.
type Options struct {
	// URL is the issuer URL (iss). Start sets it to the test server's URL.
	URL string
	// Alg is the active key's algorithm: RS256 (default) or ES256.
	Alg string
	// Keys, if set, is a JWKS of private keys to use instead of generating
	// one; the first key is active.
	Keys *jose.JSONWebKeySet
	// Now overrides the clock used for iat/exp.
	Now func() time.Time
	// DNSBL, if set, receives revocations made through RevokePath.
	DNSBL *DNSBL
}

// New returns an issuer with one signing key.
func New(opts Options) (*Issuer, error) {
	i := &Issuer{url: strings.TrimRight(opts.URL, "/"), clock: opts.Now, userinfo: map[string]bool{}, dnsbl: opts.DNSBL}
	if i.clock == nil {
		i.clock = time.Now
	}
	if opts.Keys != nil && len(opts.Keys.Keys) > 0 {
		for _, k := range opts.Keys.Keys {
			if k.IsPublic() {
				return nil, fmt.Errorf("tokenissuer: key %q has no private part", k.KeyID)
			}
		}
		i.keys = append(i.keys, opts.Keys.Keys...)
		return i, nil
	}
	if _, err := i.AddKey(opts.Alg); err != nil {
		return nil, err
	}
	return i, nil
}

// GenerateKey returns a new private JWK for alg (RS256 or ES256) with a
// random kid.
func GenerateKey(alg string) (jose.JSONWebKey, error) {
	if alg == "" {
		alg = "RS256"
	}
	var priv crypto.Signer
	var err error
	switch alg {
	case "RS256":
		priv, err = rsa.GenerateKey(rand.Reader, 2048)
	case "ES256":
		priv, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	default:
		return jose.JSONWebKey{}, fmt.Errorf("tokenissuer: unsupported key algorithm %q", alg)
	}
	if err != nil {
		return jose.JSONWebKey{}, err
	}
	kidBytes := make([]byte, 8)
	if _, err := rand.Read(kidBytes); err != nil {
		return jose.JSONWebKey{}, err
	}
	return jose.JSONWebKey{Key: priv, KeyID: fmt.Sprintf("%x", kidBytes), Algorithm: alg, Use: "sig"}, nil
}

// AddKey generates a key, publishes it, and makes it the signing key.
// Older keys stay published until RetireKey. It returns the new kid.
func (i *Issuer) AddKey(alg string) (string, error) {
	k, err := GenerateKey(alg)
	if err != nil {
		return "", err
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	i.keys = append(i.keys, k)
	i.active = len(i.keys) - 1
	return k.KeyID, nil
}

// RetireKey stops publishing kid. The active key cannot be retired.
func (i *Issuer) RetireKey(kid string) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	for n, k := range i.keys {
		if k.KeyID != kid {
			continue
		}
		if n == i.active {
			return errors.New("tokenissuer: cannot retire the active key")
		}
		activeKid := i.keys[i.active].KeyID
		i.keys = append(i.keys[:n], i.keys[n+1:]...)
		for m, k2 := range i.keys {
			if k2.KeyID == activeKid {
				i.active = m
			}
		}
		return nil
	}
	return fmt.Errorf("tokenissuer: no key %q", kid)
}

// ActiveKid returns the kid of the signing key.
func (i *Issuer) ActiveKid() string {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.keys[i.active].KeyID
}

// URL returns the issuer URL.
func (i *Issuer) URL() string {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.url
}

// SetURL sets the issuer URL.
func (i *Issuer) SetURL(u string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.url = strings.TrimRight(u, "/")
}

// SetDNSBL attaches the list RevokePath adds to.
func (i *Issuer) SetDNSBL(d *DNSBL) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.dnsbl = d
}

// PrivateKeys returns the issuer's keys, private parts included, for
// saving with SaveKeys.
func (i *Issuer) PrivateKeys() jose.JSONWebKeySet {
	i.mu.Lock()
	defer i.mu.Unlock()
	return jose.JSONWebKeySet{Keys: append([]jose.JSONWebKey(nil), i.keys...)}
}

// PublicKeys returns the published JWKS.
func (i *Issuer) PublicKeys() jose.JSONWebKeySet {
	i.mu.Lock()
	defer i.mu.Unlock()
	set := jose.JSONWebKeySet{}
	for _, k := range i.keys {
		set.Keys = append(set.Keys, k.Public())
	}
	return set
}

// RefuseAtUserinfo makes the userinfo endpoint answer 401 for tokens with
// this jti, as an IdP does for a token revoked after issue.
func (i *Issuer) RefuseAtUserinfo(jti string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.userinfo[jti] = true
}

// Bad selects a deliberately invalid token.
type Bad string

// Kinds of bad token.
const (
	Good        Bad = ""
	Expired     Bad = "expired"       // exp an hour ago
	NotYetValid Bad = "not-yet-valid" // nbf an hour from now
	AlgNone     Bad = "alg-none"      // unsigned, alg "none"
	// HS256PublicKey is HMAC-SHA256 keyed with the active key's public
	// key in PEM form, which a verifier must refuse.
	HS256PublicKey Bad = "hs256-pubkey"
	// UnknownKid is signed by a key the JWKS never publishes.
	UnknownKid Bad = "unknown-kid"
	// NoExpiry omits exp.
	NoExpiry Bad = "no-exp"
	// WrongKey is signed by a key the JWKS never publishes but carries the
	// active key's kid.
	WrongKey Bad = "wrong-key"
)

// BadKinds lists every Bad except Good.
var BadKinds = []Bad{Expired, NotYetValid, AlgNone, HS256PublicKey, UnknownKid, WrongKey, NoExpiry}

// Token describes a token to mint.
type Token struct {
	// Issuer overrides iss (default: the issuer's URL).
	Issuer string
	// Subject is sub.
	Subject string
	// Audience is aud: one value is written as a string, more as a list.
	Audience []string
	// Project is amsc_project_context; empty omits it.
	Project string
	// ID is jti; empty means a generated one. Use OmitID to leave it out.
	ID     string
	OmitID bool
	// Lifetime is exp - iat; zero means 10 minutes.
	Lifetime time.Duration
	// Extra claims, written last (they override the fields above).
	Extra map[string]any
	// Bad, if set, makes a token the authenticators must refuse.
	Bad Bad
}

// MintRequest is the JSON body of a POST to MintPath.
type MintRequest struct {
	Issuer          string         `json:"iss,omitempty"`
	Subject         string         `json:"sub,omitempty"`
	Audience        []string       `json:"aud,omitempty"`
	Project         string         `json:"amsc_project_context,omitempty"`
	ID              string         `json:"jti,omitempty"`
	OmitID          bool           `json:"omit_jti,omitempty"`
	LifetimeSeconds int            `json:"lifetime_seconds,omitempty"`
	Extra           map[string]any `json:"extra,omitempty"`
	Bad             Bad            `json:"bad,omitempty"`
}

// Token converts the request.
func (m MintRequest) Token() Token {
	return Token{
		Issuer: m.Issuer, Subject: m.Subject, Audience: m.Audience, Project: m.Project,
		ID: m.ID, OmitID: m.OmitID, Lifetime: time.Duration(m.LifetimeSeconds) * time.Second,
		Extra: m.Extra, Bad: m.Bad,
	}
}

// Keycard returns a Token shaped like an AmSC Keycard.
func Keycard(sub, project, audience string) Token {
	return Token{Subject: sub, Project: project, Audience: []string{audience}}
}

// Claims returns the payload Mint would sign for t.
func (i *Issuer) Claims(t Token) map[string]any {
	i.mu.Lock()
	url := i.url
	now := i.clock()
	i.seq++
	seq := i.seq
	i.mu.Unlock()

	c := map[string]any{}
	c["iss"] = url
	if t.Issuer != "" {
		c["iss"] = t.Issuer
	}
	if t.Subject != "" {
		c["sub"] = t.Subject
	}
	switch len(t.Audience) {
	case 0:
	case 1:
		c["aud"] = t.Audience[0]
	default:
		c["aud"] = t.Audience
	}
	if t.Project != "" {
		c["amsc_project_context"] = t.Project
	}
	if !t.OmitID {
		jti := t.ID
		if jti == "" {
			r := make([]byte, 8)
			_, _ = rand.Read(r)
			jti = fmt.Sprintf("test-%d-%x", seq, r)
		}
		c["jti"] = jti
	}
	life := t.Lifetime
	if life == 0 {
		life = 10 * time.Minute
	}
	iat := now
	switch t.Bad {
	case Expired:
		iat = now.Add(-time.Hour - life)
	case NotYetValid:
		c["nbf"] = now.Add(time.Hour).Unix()
	}
	c["iat"] = iat.Unix()
	if t.Bad != NoExpiry {
		c["exp"] = iat.Add(life).Unix()
	}
	maps.Copy(c, t.Extra)
	return c
}

// Mint signs t.
func (i *Issuer) Mint(t Token) (string, error) {
	return i.Sign(i.Claims(t), t.Bad)
}

// Sign signs an arbitrary payload. bad may be AlgNone, HS256PublicKey or
// UnknownKid to choose a bad signature; other values sign normally.
func (i *Issuer) Sign(claims map[string]any, bad Bad) (string, error) {
	i.mu.Lock()
	key := i.keys[i.active]
	i.mu.Unlock()

	switch bad {
	case AlgNone:
		return unsigned(claims, key.KeyID)
	case HS256PublicKey:
		pub := key.Public()
		der, err := x509.MarshalPKIXPublicKey(pub.Key)
		if err != nil {
			return "", err
		}
		pemBytes := pemEncode("PUBLIC KEY", der)
		return sign(claims, jose.SigningKey{Algorithm: jose.HS256, Key: pemBytes}, key.KeyID)
	case UnknownKid, WrongKey:
		stray, err := GenerateKey(key.Algorithm)
		if err != nil {
			return "", err
		}
		kid := stray.KeyID
		if bad == WrongKey {
			kid = key.KeyID
		}
		return sign(claims, jose.SigningKey{Algorithm: jose.SignatureAlgorithm(stray.Algorithm), Key: stray.Key}, kid)
	}
	return sign(claims, jose.SigningKey{Algorithm: jose.SignatureAlgorithm(key.Algorithm), Key: key.Key}, key.KeyID)
}

func sign(claims map[string]any, sk jose.SigningKey, kid string) (string, error) {
	opts := (&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", kid)
	signer, err := jose.NewSigner(sk, opts)
	if err != nil {
		return "", err
	}
	return jwt.Signed(signer).Claims(claims).Serialize()
}

func unsigned(claims map[string]any, kid string) (string, error) {
	h, err := json.Marshal(map[string]string{"alg": "none", "typ": "JWT", "kid": kid})
	if err != nil {
		return "", err
	}
	p, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	enc := base64.RawURLEncoding
	return enc.EncodeToString(h) + "." + enc.EncodeToString(p) + ".", nil
}

// Handler serves the discovery document, the JWKS, userinfo, the
// authorization code flow (AuthorizePath, TokenPath), and the test
// endpoints MintPath (POST a JSON Token, get the JWT back as text) and
// RevokePath (POST iss and jti form values; needs a DNSBL).
func (i *Issuer) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+DiscoveryPath, func(w http.ResponseWriter, r *http.Request) {
		u := i.URL()
		writeJSON(w, map[string]any{
			"issuer":                                u,
			"jwks_uri":                              u + JWKSPath,
			"userinfo_endpoint":                     u + UserinfoPath,
			"id_token_signing_alg_values_supported": []string{"RS256", "ES256"},
			"response_types_supported":              []string{"code"},
			"subject_types_supported":               []string{"public"},
			"authorization_endpoint":                u + AuthorizePath,
			"token_endpoint":                        u + TokenPath,
			"grant_types_supported":                 []string{"authorization_code"},
			"code_challenge_methods_supported":      []string{"S256"},
			"token_endpoint_auth_methods_supported": []string{"client_secret_basic", "client_secret_post", "none"},
		})
	})
	mux.HandleFunc("GET "+JWKSPath, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, i.PublicKeys())
	})
	mux.HandleFunc("GET "+UserinfoPath, i.serveUserinfo)
	mux.HandleFunc("GET "+AuthorizePath, i.authorize)
	mux.HandleFunc("POST "+AuthorizePath, i.authorize)
	mux.HandleFunc("POST "+TokenPath, i.token)
	mux.HandleFunc("POST "+MintPath, func(w http.ResponseWriter, r *http.Request) {
		var req MintRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		tok, err := i.Mint(req.Token())
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprintln(w, tok)
	})
	mux.HandleFunc("POST "+RevokePath, func(w http.ResponseWriter, r *http.Request) {
		i.mu.Lock()
		bl := i.dnsbl
		i.mu.Unlock()
		if bl == nil {
			http.Error(w, "no DNSBL configured", http.StatusNotFound)
			return
		}
		iss, jti := r.FormValue("iss"), r.FormValue("jti")
		if iss == "" {
			iss = i.URL()
		}
		if jti == "" {
			http.Error(w, "jti is required", http.StatusBadRequest)
			return
		}
		name := bl.Revoke(iss, jti)
		fmt.Fprintln(w, name)
	})
	return mux
}

// serveUserinfo answers 200 with sub for a token this issuer signed with
// a published key that has not expired and has not been refused with
// RefuseAtUserinfo, and 401 otherwise.
func (i *Issuer) serveUserinfo(w http.ResponseWriter, r *http.Request) {
	raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		http.Error(w, "no bearer token", http.StatusUnauthorized)
		return
	}
	claims, err := i.verifyOwn(raw)
	if err != nil {
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	i.mu.Lock()
	refused := i.userinfo[fmt.Sprint(claims["jti"])]
	i.mu.Unlock()
	if refused {
		http.Error(w, "token revoked", http.StatusUnauthorized)
		return
	}
	writeJSON(w, map[string]any{"sub": claims["sub"]})
}

func (i *Issuer) verifyOwn(raw string) (map[string]any, error) {
	tok, err := jwt.ParseSigned(raw, []jose.SignatureAlgorithm{jose.RS256, jose.ES256})
	if err != nil {
		return nil, err
	}
	set := i.PublicKeys()
	var kid string
	if len(tok.Headers) > 0 {
		kid = tok.Headers[0].KeyID
	}
	for _, k := range set.Key(kid) {
		var c map[string]any
		var std jwt.Claims
		if err := tok.Claims(k.Key, &c, &std); err != nil {
			continue
		}
		if std.Expiry == nil || i.clock().After(std.Expiry.Time()) {
			return nil, errors.New("token expired")
		}
		return c, nil
	}
	return nil, errors.New("token not signed by this issuer")
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// SaveKeys writes the issuer's private keys to path (mode 0600), so a
// separate `iri-test-issuer mint` can sign with the key a running
// `iri-test-issuer serve` publishes.
func SaveKeys(path string, set jose.JSONWebKeySet) error {
	b, err := json.MarshalIndent(set, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o600)
}

// LoadKeys reads a key file written by SaveKeys.
func LoadKeys(path string) (*jose.JSONWebKeySet, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var set jose.JSONWebKeySet
	if err := json.Unmarshal(b, &set); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &set, nil
}
