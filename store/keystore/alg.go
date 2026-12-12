package keystore

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/cloudflare/circl/sign/mldsa/mldsa44"
	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
	"github.com/cloudflare/circl/sign/mldsa/mldsa87"
	"github.com/go-jose/go-jose/v4"
)

// Signing algorithms keys can be made for, by their JOSE names. ML-DSA is
// RFC 9964: pure ML-DSA with an empty context, AKP keys.
const (
	RS256   = "RS256"
	ES256   = "ES256"
	MLDSA44 = "ML-DSA-44"
	MLDSA65 = "ML-DSA-65"
	MLDSA87 = "ML-DSA-87"
)

// Algorithms lists every supported algorithm.
var Algorithms = []string{RS256, ES256, MLDSA44, MLDSA65, MLDSA87}

// RSABits is the size of new RSA keys.
const RSABits = 3072

// minRSABits is the smallest stored RSA key Keys accepts.
const minRSABits = 2048

// mldsaSeedSize is the size of an ML-DSA private key as stored: the seed
// it is derived from (RFC 9964's "priv").
const mldsaSeedSize = 32

// CanonicalAlgorithm returns the supported algorithm s names, ignoring
// case, and whether there is one.
func CanonicalAlgorithm(s string) (string, bool) {
	for _, a := range Algorithms {
		if strings.EqualFold(a, strings.TrimSpace(s)) {
			return a, true
		}
	}
	return "", false
}

// IsMLDSA reports whether alg is one of the ML-DSA algorithms.
func IsMLDSA(alg string) bool {
	return alg == MLDSA44 || alg == MLDSA65 || alg == MLDSA87
}

// Generate returns a new private key for alg.
func Generate(alg string) (crypto.Signer, error) {
	switch alg {
	case RS256:
		return rsa.GenerateKey(rand.Reader, RSABits)
	case ES256:
		return ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	case MLDSA44, MLDSA65, MLDSA87:
		seed := make([]byte, mldsaSeedSize)
		if _, err := rand.Read(seed); err != nil {
			return nil, fmt.Errorf("keystore: %w", err)
		}
		return mldsaFromSeed(alg, seed)
	default:
		return nil, fmt.Errorf("keystore: algorithm %q is not one of %s", alg, strings.Join(Algorithms, ", "))
	}
}

// mldsaFromSeed derives the alg private key from its 32-byte seed.
func mldsaFromSeed(alg string, seed []byte) (crypto.Signer, error) {
	if len(seed) != mldsaSeedSize {
		return nil, fmt.Errorf("keystore: an %s seed is %d bytes, not %d", alg, mldsaSeedSize, len(seed))
	}
	var s [mldsaSeedSize]byte
	copy(s[:], seed)
	switch alg {
	case MLDSA44:
		_, sk := mldsa44.NewKeyFromSeed(&s)
		return sk, nil
	case MLDSA65:
		_, sk := mldsa65.NewKeyFromSeed(&s)
		return sk, nil
	case MLDSA87:
		_, sk := mldsa87.NewKeyFromSeed(&s)
		return sk, nil
	}
	return nil, fmt.Errorf("keystore: %q is not an ML-DSA algorithm", alg)
}

// algorithmOf is the algorithm s signs with, or "" for a key no supported
// algorithm uses.
func algorithmOf(s crypto.Signer) string {
	switch k := s.(type) {
	case *rsa.PrivateKey:
		if k.N.BitLen() >= minRSABits {
			return RS256
		}
	case *ecdsa.PrivateKey:
		if k.Curve == elliptic.P256() {
			return ES256
		}
	case *mldsa44.PrivateKey:
		return MLDSA44
	case *mldsa65.PrivateKey:
		return MLDSA65
	case *mldsa87.PrivateKey:
		return MLDSA87
	}
	return ""
}

// marshalPrivate encodes s for sealing: PKCS #8 for RSA and EC keys, the
// seed for ML-DSA keys.
func marshalPrivate(s crypto.Signer) ([]byte, error) {
	if IsMLDSA(algorithmOf(s)) {
		seed := mldsaSeed(s)
		if len(seed) != mldsaSeedSize {
			return nil, fmt.Errorf("keystore: the ML-DSA key has no seed")
		}
		return seed, nil
	}
	return x509.MarshalPKCS8PrivateKey(s)
}

func mldsaSeed(s crypto.Signer) []byte {
	switch k := s.(type) {
	case *mldsa44.PrivateKey:
		return k.Seed()
	case *mldsa65.PrivateKey:
		return k.Seed()
	case *mldsa87.PrivateKey:
		return k.Seed()
	}
	return nil
}

// parsePrivate decodes what marshalPrivate wrote for alg.
func parsePrivate(alg string, b []byte) (crypto.Signer, error) {
	if IsMLDSA(alg) {
		return mldsaFromSeed(alg, b)
	}
	priv, err := x509.ParsePKCS8PrivateKey(b)
	if err != nil {
		return nil, err
	}
	s, ok := priv.(crypto.Signer)
	if !ok {
		return nil, fmt.Errorf("keystore: %T is not a signing key", priv)
	}
	return s, nil
}

// mldsaPublic is the encoded ML-DSA public key of s.
func mldsaPublic(s crypto.Signer) []byte {
	switch k := s.Public().(type) {
	case *mldsa44.PublicKey:
		return k.Bytes()
	case *mldsa65.PublicKey:
		return k.Bytes()
	case *mldsa87.PublicKey:
		return k.Bytes()
	}
	return nil
}

// akp is an RFC 9964 public AKP JWK.
type akp struct {
	Kty string `json:"kty"`
	Kid string `json:"kid,omitempty"`
	Use string `json:"use,omitempty"`
	Alg string `json:"alg"`
	Pub string `json:"pub"`
}

// publicJWK is the public JWK of s for alg.
func publicJWK(s crypto.Signer, alg, kid string) (json.RawMessage, error) {
	if IsMLDSA(alg) {
		return json.Marshal(akp{Kty: "AKP", Kid: kid, Use: "sig", Alg: alg, Pub: base64.RawURLEncoding.EncodeToString(mldsaPublic(s))})
	}
	return json.Marshal(jose.JSONWebKey{Key: s.Public(), KeyID: kid, Algorithm: alg, Use: "sig"})
}

// thumbprint is the RFC 7638 thumbprint of s's public key, base64url; for
// AKP keys over "alg", "kty" and "pub" (RFC 9964).
func thumbprint(s crypto.Signer) (string, error) {
	alg := algorithmOf(s)
	if IsMLDSA(alg) {
		// Members in lexicographic order, no whitespace (RFC 7638).
		b, err := json.Marshal(struct {
			Alg string `json:"alg"`
			Kty string `json:"kty"`
			Pub string `json:"pub"`
		}{alg, "AKP", base64.RawURLEncoding.EncodeToString(mldsaPublic(s))})
		if err != nil {
			return "", err
		}
		sum := sha256.Sum256(b)
		return base64.RawURLEncoding.EncodeToString(sum[:]), nil
	}
	jwk := jose.JSONWebKey{Key: s.Public()}
	tp, err := jwk.Thumbprint(crypto.SHA256)
	if err != nil {
		return "", fmt.Errorf("keystore: key thumbprint: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(tp), nil
}

// SignMLDSA signs msg with the ML-DSA key s: pure ML-DSA, empty context,
// hedged with fresh randomness (FIPS 204 Algorithm 2, as RFC 9964 uses it).
func SignMLDSA(s crypto.Signer, msg []byte) ([]byte, error) {
	switch k := s.(type) {
	case *mldsa44.PrivateKey:
		sig := make([]byte, mldsa44.SignatureSize)
		return sig, mldsa44.SignTo(k, msg, nil, true, sig)
	case *mldsa65.PrivateKey:
		sig := make([]byte, mldsa65.SignatureSize)
		return sig, mldsa65.SignTo(k, msg, nil, true, sig)
	case *mldsa87.PrivateKey:
		sig := make([]byte, mldsa87.SignatureSize)
		return sig, mldsa87.SignTo(k, msg, nil, true, sig)
	}
	return nil, fmt.Errorf("keystore: %T is not an ML-DSA key", s)
}

// VerifyMLDSA reports whether sig is a valid alg signature of msg by the
// encoded public key pub, with an empty context.
func VerifyMLDSA(alg string, pub, msg, sig []byte) bool {
	switch alg {
	case MLDSA44:
		var pk mldsa44.PublicKey
		return pk.UnmarshalBinary(pub) == nil && mldsa44.Verify(&pk, msg, nil, sig)
	case MLDSA65:
		var pk mldsa65.PublicKey
		return pk.UnmarshalBinary(pub) == nil && mldsa65.Verify(&pk, msg, nil, sig)
	case MLDSA87:
		var pk mldsa87.PublicKey
		return pk.UnmarshalBinary(pub) == nil && mldsa87.Verify(&pk, msg, nil, sig)
	}
	return false
}
