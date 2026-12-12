package condor

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/crypto/hkdf"
)

// readSigningKey reads and unscrambles an HTCondor signing key file
// (XOR with the repeating 0xDEADBEEF mask).
func readSigningKey(path string) ([]byte, error) {
	raw, err := os.ReadFile(path) //nolint:gosec // G304: the operator-configured SEC_PASSWORD_DIRECTORY
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, fmt.Errorf("signing key %s is empty", path)
	}
	mask := []byte{0xde, 0xad, 0xbe, 0xef}
	key := make([]byte, len(raw))
	for i := range raw {
		key[i] = raw[i] ^ mask[i%len(mask)]
	}
	return key, nil
}

// signIDToken returns an HTCondor IDTOKEN signed with key (the unscrambled
// signing key named keyID), with jti as its token id; an empty jti gets a
// random one. It produces the same bytes as cedar's security.GenerateJWT
// for the same inputs, without reading the key from disk on every call.
func signIDToken(key []byte, keyID, subject, issuer string, issuedAt, expiration int64, jti string) (string, error) {
	if jti == "" {
		b := make([]byte, 16)
		if _, err := rand.Read(b); err != nil {
			return "", fmt.Errorf("generating jti: %w", err)
		}
		jti = hex.EncodeToString(b)
	}
	// A POOL key is doubled before key derivation, as HTCondor does.
	ikm := key
	if keyID == "POOL" {
		ikm = append(append(make([]byte, 0, 2*len(key)), key...), key...)
	}
	// Maps marshal with sorted keys, which is the byte order
	// GenerateJWT produces.
	header, err := json.Marshal(map[string]string{"alg": "HS256", "typ": "JWT", "kid": keyID})
	if err != nil {
		return "", err
	}
	claims := map[string]any{"sub": subject, "jti": jti, "iat": issuedAt, "exp": expiration}
	if issuer != "" {
		claims["iss"] = issuer
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	signed := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(payload)

	jwtKey := make([]byte, 32)
	if _, err := io.ReadFull(hkdf.New(sha256.New, ikm, []byte("htcondor"), []byte("master jwt")), jwtKey); err != nil {
		return "", fmt.Errorf("deriving the token key: %w", err)
	}
	mac := hmac.New(sha256.New, jwtKey)
	mac.Write([]byte(signed))
	return signed + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), nil
}

// LoadKey reads the signing key into memory. Minting reads it on first
// use otherwise; a server that gives up root calls LoadKey before, since
// the key file is readable by root only. The key is read once: a key
// replaced on disk takes effect when the server restarts.
func (t *IDTokens) LoadKey() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.loadKeyLocked()
}

func (t *IDTokens) loadKeyLocked() error {
	if t.key != nil {
		return nil
	}
	key, err := readSigningKey(filepath.Join(t.KeyDir, t.keyID()))
	if err != nil {
		return fmt.Errorf("reading the IDTOKEN signing key: %w", err)
	}
	t.key = key
	return nil
}

func (t *IDTokens) keyID() string {
	if t.KeyID == "" {
		return "POOL"
	}
	return t.KeyID
}
