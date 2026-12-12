// Package testtoken mints test tokens that a running server accepts as if
// one of its authentication providers had issued them, the way
// condor_test_token does for an HTCondor daemon's SciTokens cache.
//
// The client generates a key pair, asks the server over a cedar command
// to trust the public key for one provider's issuer for a bounded time,
// and signs a token with the private key. The server keeps the public key
// in memory only (jwtauth.KeySource.AddTemporaryKey) and drops it when it
// expires; the private key never leaves the client. The command requires
// ADMINISTRATOR authorization and is refused unless IRI_TEST_TOKENS is
// true.
package testtoken

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/bbockelm/htcondor-iri/auth/jwtauth"
)

// Command is the cedar command number of the key installation.
//
// HTCondor allocates command numbers in blocks of 1000 per daemon or
// purpose (condor_commands.h). 77000 lies in the gap between
// DCGRIDMANAGER_BASE (73000) and CREDD_BASE (81000) that HTCondor has
// never allocated; the two retired blocks in that range are taken by
// other Go daemons (golang-ccb at 70000, the former TRANSFERD_BASE 74000
// by htcondordb and cedar's audit commands). A command number only has to
// be unique within the daemon that registers it, and htcondor-iri
// otherwise registers only DaemonCore's own commands (60000 and up) and
// the audit reader (74500).
const Command = 77000

// Permission is the authorization level the command requires.
const Permission = "ADMINISTRATOR"

// Lifetimes of an installed key.
const (
	DefaultLifetime = 10 * time.Minute
	MaxLifetime     = time.Hour
)

// Algorithms the client can generate keys for, in order of preference.
var Algorithms = []string{"ES256", "RS256"}

// KeyIDPrefix starts every test key's kid, so the server's log and access
// lines show at a glance that a request used a test token. The key source
// refuses a temporary key without it.
const KeyIDPrefix = jwtauth.TemporaryKeyIDPrefix

// GenerateKey returns a new private signing key for alg (ES256 or RS256)
// with a random kid.
func GenerateKey(alg string) (jose.JSONWebKey, error) {
	var key crypto.Signer
	var err error
	switch alg {
	case "ES256":
		key, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	case "RS256":
		key, err = rsa.GenerateKey(rand.Reader, 2048)
	default:
		return jose.JSONWebKey{}, fmt.Errorf("testtoken: cannot generate %q keys (%v)", alg, Algorithms)
	}
	if err != nil {
		return jose.JSONWebKey{}, err
	}
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return jose.JSONWebKey{}, err
	}
	return jose.JSONWebKey{Key: key, KeyID: KeyIDPrefix + hex.EncodeToString(b), Algorithm: alg, Use: "sig"}, nil
}

// PickAlgorithm returns the first of Algorithms that accepted lists.
func PickAlgorithm(accepted []string) (string, error) {
	for _, a := range Algorithms {
		if slices.Contains(accepted, a) {
			return a, nil
		}
	}
	return "", fmt.Errorf("testtoken: the provider accepts %v, none of which this tool can sign (%v)", accepted, Algorithms)
}

// Claims is a test token's payload. Extra holds any further claims; it
// cannot override the standard ones.
type Claims struct {
	Issuer   string
	Subject  string
	Audience []string
	Expires  time.Time
	Extra    map[string]any
}

// reserved claims are set from Claims' fields only.
var reserved = []string{"iss", "sub", "aud", "exp", "iat", "nbf", "jti"}

// Reserved reports whether name is a claim Mint sets itself.
func Reserved(name string) bool { return slices.Contains(reserved, name) }

// Mint signs c with priv. It sets iat and nbf to now and a random jti.
func Mint(priv jose.JSONWebKey, c Claims, now time.Time) (string, error) {
	if c.Issuer == "" || c.Subject == "" || len(c.Audience) == 0 {
		return "", errors.New("testtoken: issuer, subject and audience are required")
	}
	alg := jose.SignatureAlgorithm(priv.Algorithm)
	sig, err := jose.NewSigner(jose.SigningKey{Algorithm: alg, Key: priv.Key},
		(&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", priv.KeyID))
	if err != nil {
		return "", fmt.Errorf("testtoken: %w", err)
	}
	jti := make([]byte, 16)
	if _, err := rand.Read(jti); err != nil {
		return "", err
	}
	payload := map[string]any{}
	for k, v := range c.Extra {
		if Reserved(k) {
			return "", fmt.Errorf("testtoken: claim %q is set by the tool", k)
		}
		payload[k] = v
	}
	std := jwt.Claims{
		Issuer:    c.Issuer,
		Subject:   c.Subject,
		Audience:  jwt.Audience(c.Audience),
		Expiry:    jwt.NewNumericDate(c.Expires),
		IssuedAt:  jwt.NewNumericDate(now),
		NotBefore: jwt.NewNumericDate(now),
		ID:        hex.EncodeToString(jti),
	}
	return jwt.Signed(sig).Claims(std).Claims(payload).Serialize()
}
