// Package issuer is the off-host topology's SciTokens issuer. It mints
// short-lived SciTokens for local users with keys from the keystore, and
// serves the issuer metadata and JWKS that the schedd host's SciTokens
// library fetches to verify them.
//
// The schedd trusts the issuer through one line in its CERTIFICATE_MAPFILE
// (see MapfileLine). Deleting that line revokes the server.
package issuer

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/htcondor/cedar/security"

	"github.com/bbockelm/htcondor-iri/store/keystore"
)

// Scopes granted by the tokens. HTCondor turns each condor:/<LEVEL> scope
// into an authorization level the session may use.
const (
	UserScope    = "condor:/READ condor:/WRITE"
	ServiceScope = "condor:/READ"
)

// AnyAudience is the scitokens:2.0 audience every verifier accepts.
const AnyAudience = "ANY"

// ProfileVersion is the token profile claimed in "ver". scitokens-cpp
// then requires "aud" and does not insist on checking unknown claims.
const ProfileVersion = "scitoken:2.0"

// userRE is the local user names tokens are minted for. MapfileLine's
// pattern accepts exactly these subjects, so the "@" of a user@domain
// identity can never reach the schedd from this issuer.
var userRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]{0,63}$`)

// userPattern is userRE as written into the mapfile line.
const userPattern = `[A-Za-z_][A-Za-z0-9_.-]*`

// refusedUsers are accounts no request may act as: the superuser and the
// HTCondor daemon account.
var refusedUsers = map[string]bool{"root": true, "condor": true}

// Keys is the part of the keystore the issuer reads.
type Keys interface {
	Keys(ctx context.Context) ([]keystore.Key, error)
}

// Options configures New.
type Options struct {
	// URL is the issuer ("iss"), an https URL. Its metadata is served at
	// URL + "/.well-known/openid-configuration" and its keys at
	// URL + "/jwks".
	URL string
	// Audience is the "aud" claim: an entry of the schedd host's
	// SCITOKENS_SERVER_AUDIENCE, or AnyAudience.
	Audience string
	// ServiceUser is the server's own account, the subject of
	// ServiceToken.
	ServiceUser string
	// Keys supplies the signing keys.
	Keys Keys
	// Algorithm signs the tokens (keystore.Algorithms). Default RS256.
	Algorithm string
	// Standby are algorithms whose keys are published but do not sign,
	// so that switching Algorithm to one of them needs no lead time.
	// Keys of algorithms in neither are neither published nor used.
	Standby []string
	// Lifetime of each token. A cached token is reused until less than a
	// fifth of it remains. Default 20 minutes.
	Lifetime time.Duration
	// Reload is how often the key set is re-read from Keys, so a rotation
	// made by the CLI is picked up. Default 1 minute.
	Reload time.Duration
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// Issuer mints SciTokens. It implements condor.Credentials, offering the
// tokens over SCITOKENS only. It is safe for concurrent use.
type Issuer struct {
	o    Options
	path string

	mu       sync.Mutex
	keys     []keystore.Key
	loadedAt time.Time
	cache    map[string]cachedToken
}

type cachedToken struct {
	tok string
	kid string
	exp time.Time
}

// New returns an Issuer. It does not read the keys until first use.
func New(o Options) (*Issuer, error) {
	u, err := url.Parse(o.URL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("issuer: URL %q must be an https URL without query or fragment "+
			"(the SciTokens library refuses other issuers)", o.URL)
	}
	if o.Audience == "" {
		return nil, errors.New("issuer: Audience is required")
	}
	if o.Keys == nil {
		return nil, errors.New("issuer: Keys is required")
	}
	if o.Lifetime <= 0 {
		o.Lifetime = 20 * time.Minute
	}
	if o.Reload <= 0 {
		o.Reload = time.Minute
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Algorithm == "" {
		o.Algorithm = keystore.RS256
	}
	alg, ok := keystore.CanonicalAlgorithm(o.Algorithm)
	if !ok {
		return nil, fmt.Errorf("issuer: signing algorithm %q is not one of %s", o.Algorithm, strings.Join(keystore.Algorithms, ", "))
	}
	if !Presentable(alg) {
		return nil, fmt.Errorf("issuer: this build's HTCondor client library cannot present %s tokens to a schedd; "+
			"sign with another algorithm and keep %s as a standby algorithm", alg, alg)
	}
	o.Algorithm = alg
	standby := []string{}
	for _, a := range o.Standby {
		c, ok := keystore.CanonicalAlgorithm(a)
		if !ok {
			return nil, fmt.Errorf("issuer: standby algorithm %q is not one of %s", a, strings.Join(keystore.Algorithms, ", "))
		}
		if c != alg && !slices.Contains(standby, c) {
			standby = append(standby, c)
		}
	}
	o.Standby = standby
	o.URL = strings.TrimRight(o.URL, "/")
	return &Issuer{o: o, path: strings.TrimRight(u.EscapedPath(), "/")}, nil
}

// URL returns the issuer URL ("iss").
func (i *Issuer) URL() string { return i.o.URL }

// Audience returns the "aud" claim the tokens carry.
func (i *Issuer) Audience() string { return i.o.Audience }

// Algorithm returns the algorithm that signs the tokens.
func (i *Issuer) Algorithm() string { return i.o.Algorithm }

// Algorithms returns the algorithms whose keys are published: the signing
// algorithm, then the standby algorithms.
func (i *Issuer) Algorithms() []string {
	return append([]string{i.o.Algorithm}, i.o.Standby...)
}

// Presentable reports whether the HTCondor client library this server is
// built with recognises an alg-signed token as a SciToken, and so will
// present it to a schedd.
func Presentable(alg string) bool {
	h := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"` + alg + `","typ":"JWT"}`))
	return security.IsSciToken(h + ".e30.c2ln")
}

// AuthMethods reports that these tokens are presented with SCITOKENS and
// nothing else.
func (i *Issuer) AuthMethods() []security.AuthMethod {
	return []security.AuthMethod{security.AuthSciTokens}
}

// UserToken returns a SciToken for localUser with UserScope.
func (i *Issuer) UserToken(ctx context.Context, localUser string) (string, error) {
	if err := CheckUser(localUser); err != nil {
		return "", err
	}
	if localUser == i.o.ServiceUser {
		return "", fmt.Errorf("issuer: %q is the server's own account, not a user", localUser)
	}
	return i.mint(ctx, localUser, UserScope)
}

// ServiceToken returns a SciToken for the server's own account with
// ServiceScope.
func (i *Issuer) ServiceToken(ctx context.Context) (string, error) {
	if i.o.ServiceUser == "" {
		return "", errors.New("issuer: ServiceUser is not set")
	}
	if err := CheckUser(i.o.ServiceUser); err != nil {
		return "", err
	}
	return i.mint(ctx, i.o.ServiceUser, ServiceScope)
}

// CheckUser refuses names the issuer never mints for: anything but a
// plain local account name, and root and condor.
func CheckUser(name string) error {
	if !userRE.MatchString(name) {
		return fmt.Errorf("issuer: %q is not a local account name", name)
	}
	if refusedUsers[name] {
		return fmt.Errorf("issuer: refusing to mint a token for %q", name)
	}
	return nil
}

// Claims are the claims of a minted token.
type Claims struct {
	jwt.Claims
	Scope   string `json:"scope"`
	Version string `json:"ver"`
}

func (i *Issuer) mint(ctx context.Context, sub, scope string) (string, error) {
	now := i.o.Now()
	i.mu.Lock()
	defer i.mu.Unlock()
	key, err := i.signingKeyLocked(ctx, now)
	if err != nil {
		return "", err
	}
	ck := sub + "\x00" + scope
	if c, ok := i.cache[ck]; ok && c.kid == key.ID && c.exp.Sub(now) > i.o.Lifetime/5 {
		return c.tok, nil
	}
	jti := make([]byte, 16)
	if _, err := rand.Read(jti); err != nil {
		return "", fmt.Errorf("issuer: %w", err)
	}
	exp := now.Add(i.o.Lifetime)
	claims := Claims{
		Claims: jwt.Claims{
			Issuer:    i.o.URL,
			Subject:   sub,
			Audience:  jwt.Audience{i.o.Audience},
			IssuedAt:  jwt.NewNumericDate(now),
			NotBefore: jwt.NewNumericDate(now),
			Expiry:    jwt.NewNumericDate(exp),
			ID:        hex.EncodeToString(jti),
		},
		Scope:   scope,
		Version: ProfileVersion,
	}
	tok, err := Sign(key, claims)
	if err != nil {
		return "", fmt.Errorf("issuer: signing a token for %s: %w", sub, err)
	}
	if i.cache == nil {
		i.cache = map[string]cachedToken{}
	}
	i.cache[ck] = cachedToken{tok: tok, kid: key.ID, exp: exp}
	return tok, nil
}

// keysLocked returns the key set, re-reading it when it is older than
// Reload.
func (i *Issuer) keysLocked(ctx context.Context, now time.Time) ([]keystore.Key, error) {
	if i.keys != nil && now.Sub(i.loadedAt) < i.o.Reload && !now.Before(i.loadedAt) {
		return i.keys, nil
	}
	keys, err := i.o.Keys.Keys(ctx)
	if err != nil {
		if i.keys != nil {
			// Keep serving with the last good set; a transient read
			// failure must not take the issuer down.
			return i.keys, nil
		}
		return nil, fmt.Errorf("issuer: reading keys: %w", err)
	}
	if keys == nil {
		keys = []keystore.Key{}
	}
	i.keys, i.loadedAt = keys, now
	return keys, nil
}

// signingKeyLocked is the newest key whose signing period has begun.
func (i *Issuer) signingKeyLocked(ctx context.Context, now time.Time) (keystore.Key, error) {
	keys, err := i.keysLocked(ctx, now)
	if err != nil {
		return keystore.Key{}, err
	}
	return SigningKey(keys, now, i.o.Algorithm)
}

// Sign returns a compact JWS of claims signed by key, with "kid" and "typ"
// in its header.
func Sign(key keystore.Key, claims any) (string, error) {
	if !keystore.IsMLDSA(key.Algorithm) {
		sig, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.SignatureAlgorithm(key.Algorithm), Key: key.Signer},
			(&jose.SignerOptions{}).WithType("JWT").WithHeader(jose.HeaderKey("kid"), key.ID))
		if err != nil {
			return "", fmt.Errorf("issuer: %w", err)
		}
		return jwt.Signed(sig).Claims(claims).Serialize()
	}
	// go-jose has no ML-DSA; the compact serialization is written here.
	header, err := json.Marshal(struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
		Typ string `json:"typ"`
	}{key.Algorithm, key.ID, "JWT"})
	if err != nil {
		return "", err
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	b64 := base64.RawURLEncoding.EncodeToString
	input := b64(header) + "." + b64(payload)
	sig, err := keystore.SignMLDSA(key.Signer, []byte(input))
	if err != nil {
		return "", err
	}
	return input + "." + b64(sig), nil
}

// SigningKey picks the alg key that signs at t: of the alg keys whose
// signing period has begun and that are not retired, the one that began
// last.
// The keystore keeps whole seconds, so keys made in the same second tie;
// a key scheduled to retire is then the older one.
func SigningKey(keys []keystore.Key, t time.Time, alg string) (keystore.Key, error) {
	var best keystore.Key
	found := false
	newer := func(k keystore.Key) bool {
		switch {
		case !k.ActiveFrom.Equal(best.ActiveFrom):
			return k.ActiveFrom.After(best.ActiveFrom)
		case !k.Created.Equal(best.Created):
			return k.Created.After(best.Created)
		default:
			return k.RetireAt.IsZero() && !best.RetireAt.IsZero()
		}
	}
	for _, k := range keys {
		if k.Algorithm != alg || !k.Signing(t) {
			continue
		}
		if !found || newer(k) {
			best, found = k, true
		}
	}
	if !found {
		return keystore.Key{}, fmt.Errorf("issuer: no %s key is active (run `htcondor-iri issuer init` or `issuer rotate`)", alg)
	}
	return best, nil
}

// JWKS is a JSON Web Key Set. Keys are kept as JSON so that key types
// go-jose does not know (AKP) are carried as they are.
type JWKS struct {
	Keys []json.RawMessage `json:"keys"`
}

// JWKS returns the published public keys: every key of a published
// algorithm not yet retired, including keys whose signing period has not
// begun.
func (i *Issuer) JWKS(ctx context.Context) (JWKS, error) {
	now := i.o.Now()
	i.mu.Lock()
	keys, err := i.keysLocked(ctx, now)
	i.mu.Unlock()
	if err != nil {
		return JWKS{}, err
	}
	return PublicSet(keys, now, i.Algorithms())
}

// PublicSet is the JWKS at t of the keys whose algorithm is one of algs,
// in the order of algs, then of keys.
func PublicSet(keys []keystore.Key, t time.Time, algs []string) (JWKS, error) {
	set := JWKS{Keys: []json.RawMessage{}}
	keys = slices.Clone(keys)
	slices.SortStableFunc(keys, func(a, b keystore.Key) int {
		return slices.Index(algs, a.Algorithm) - slices.Index(algs, b.Algorithm)
	})
	for _, k := range keys {
		if !k.Published(t) || !slices.Contains(algs, k.Algorithm) {
			continue
		}
		j, err := k.PublicJWK()
		if err != nil {
			return JWKS{}, fmt.Errorf("issuer: key %s: %w", k.ID, err)
		}
		set.Keys = append(set.Keys, j)
	}
	return set, nil
}

// MapfileLine is the CERTIFICATE_MAPFILE line that makes a schedd map this
// issuer's tokens to the local account named by their subject. It uses the
// map file's default syntax (CERTIFICATE_MAPFILE_ASSUME_HASH_KEYS false), in
// which the authenticated-name field is always a regular expression and is
// written without delimiters: a field written /.../ would require literal
// slashes around the name and never match.
func MapfileLine(issuerURL string) string {
	return `SCITOKENS ` + mapfilePattern(issuerURL) + ` \1`
}

// MapfileLineHashKeys is MapfileLine for a map file read with
// CERTIFICATE_MAPFILE_ASSUME_HASH_KEYS = true, where a regular expression
// is written between / delimiters and a / inside it as \/.
func MapfileLineHashKeys(issuerURL string) string {
	return `SCITOKENS /` + strings.ReplaceAll(mapfilePattern(issuerURL), "/", `\/`) + `/ \1`
}

func mapfilePattern(issuerURL string) string {
	return `^` + regexp.QuoteMeta(strings.TrimRight(issuerURL, "/")) + `,(` + userPattern + `)$`
}
