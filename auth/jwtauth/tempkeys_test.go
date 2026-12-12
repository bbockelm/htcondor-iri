package jwtauth

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

// syncBuffer is a log destination safe for the timer goroutine.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// tempKey returns an ES256 key pair named kid.
func tempKey(t *testing.T, kid string) (priv, pub jose.JSONWebKey) {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	priv = jose.JSONWebKey{Key: k, KeyID: kid, Algorithm: "ES256", Use: "sig"}
	return priv, priv.Public()
}

// signWith signs a token for the fixture's issuer and audience.
func signWith(t *testing.T, f *fixture, priv jose.JSONWebKey, exp time.Time) string {
	t.Helper()
	sig, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: priv},
		(&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", priv.KeyID))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := jwt.Signed(sig).Claims(jwt.Claims{
		Issuer:   f.serverURL,
		Subject:  "alice-sub",
		Audience: jwt.Audience{aud},
		Expiry:   jwt.NewNumericDate(exp),
		IssuedAt: jwt.NewNumericDate(f.clk.Now()),
		ID:       "test-jti",
	}).Serialize()
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestTemporaryKeyVerifiesUntilExpiry(t *testing.T) {
	var logs syncBuffer
	f := newFixture(t, func(kc *KeySourceConfig, _ *Config) {
		kc.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	})
	priv, pub := tempKey(t, "iri-test-1")
	expires := f.clk.Now().Add(10 * time.Minute)
	raw := signWith(t, f, priv, expires)

	if err := f.verify(t, raw); !errors.Is(err, ErrUnknownKey) {
		t.Fatalf("before install: %v, want ErrUnknownKey", err)
	}
	if err := f.keys.AddTemporaryKey(TemporaryKey{Key: pub, Expires: expires, Note: "root@host"}); err != nil {
		t.Fatal(err)
	}
	c, err := f.verifier.Verify(context.Background(), raw)
	if err != nil {
		t.Fatalf("after install: %v", err)
	}
	if c.TemporaryKey != "iri-test-1" || c.Subject != "alice-sub" {
		t.Errorf("claims %+v, want TemporaryKey iri-test-1", c)
	}
	// The issuer's own tokens still verify, and are not marked.
	c, err = f.verifier.Verify(context.Background(), f.token(t, nil))
	if err != nil || c.TemporaryKey != "" {
		t.Errorf("issuer token: %v TemporaryKey=%q", err, c.TemporaryKey)
	}
	if got := f.keys.TemporaryKeys(); len(got) != 1 || got[0].Key.KeyID != "iri-test-1" {
		t.Errorf("TemporaryKeys = %+v", got)
	}
	if !strings.Contains(logs.String(), "temporary verification key installed") || !strings.Contains(logs.String(), "root@host") {
		t.Errorf("install not logged: %s", logs.String())
	}

	// Past the key's expiry, the token is refused even before the
	// removal timer runs (the fixture's clock is not the timer's).
	f.clk.Advance(10*time.Minute + time.Second)
	if err := f.verify(t, raw); !errors.Is(err, ErrUnknownKey) && !errors.Is(err, ErrExpired) {
		t.Fatalf("after expiry: %v", err)
	}
	if got := f.keys.TemporaryKeys(); len(got) != 0 {
		t.Errorf("TemporaryKeys after expiry = %d keys", len(got))
	}
}

func TestTemporaryKeyRemovedByTimer(t *testing.T) {
	var logs syncBuffer
	ks, err := NewKeySource(KeySourceConfig{
		JWKSURL: "http://127.0.0.1:1/jwks",
		Logger:  slog.New(slog.NewTextHandler(&logs, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	_, pub := tempKey(t, "iri-test-timer")
	if err := ks.AddTemporaryKey(TemporaryKey{Key: pub, Expires: time.Now().Add(50 * time.Millisecond)}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(logs.String(), "temporary verification key expired and removed") {
		if time.Now().After(deadline) {
			t.Fatalf("no removal logged: %s", logs.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	ks.temp.mu.Lock()
	n := len(ks.temp.keys)
	ks.temp.mu.Unlock()
	if n != 0 {
		t.Errorf("%d keys left after the timer", n)
	}
}

func TestTemporaryKeyWithoutIssuer(t *testing.T) {
	// The issuer cannot be reached: a temporary key still verifies.
	f := newFixture(t, func(kc *KeySourceConfig, _ *Config) {
		kc.Client = &http.Client{Transport: failingTransport{}}
	})
	priv, pub := tempKey(t, "iri-test-offline")
	exp := f.clk.Now().Add(time.Minute)
	if err := f.keys.AddTemporaryKey(TemporaryKey{Key: pub, Expires: exp}); err != nil {
		t.Fatal(err)
	}
	if err := f.verify(t, signWith(t, f, priv, exp)); err != nil {
		t.Fatalf("verify with the issuer down: %v", err)
	}
	// The algorithm list falls back to the defaults, which include ES256;
	// a token naming a key that is neither temporary nor fetchable fails.
	other, _ := tempKey(t, "iri-test-other")
	if err := f.verify(t, signWith(t, f, other, exp)); !errors.Is(err, ErrKeysUnusable) {
		t.Errorf("unknown kid with the issuer down: %v, want ErrKeysUnusable", err)
	}
}

func TestTemporaryKeyRefusals(t *testing.T) {
	f := newFixture(t, nil)
	now := f.clk.Now()
	priv, pub := tempKey(t, "iri-test-r")
	noKid := pub
	noKid.KeyID = ""
	encKey := pub
	encKey.Use = "enc"
	cases := []struct {
		name string
		k    TemporaryKey
		want error
	}{
		{"private key", TemporaryKey{Key: priv, Expires: now.Add(time.Minute)}, ErrTemporaryKeyInvalid},
		{"no kid", TemporaryKey{Key: noKid, Expires: now.Add(time.Minute)}, ErrTemporaryKeyInvalid},
		{"symmetric", TemporaryKey{Key: jose.JSONWebKey{Key: []byte("secretsecretsecretsecretsecret!!"), KeyID: "h", Algorithm: "HS256"}, Expires: now.Add(time.Minute)}, ErrTemporaryKeyInvalid},
		{"encryption key", TemporaryKey{Key: encKey, Expires: now.Add(time.Minute)}, ErrTemporaryKeyInvalid},
		{"expired", TemporaryKey{Key: pub, Expires: now.Add(-time.Second)}, ErrTemporaryKeyInvalid},
	}
	for _, tc := range cases {
		if err := f.keys.AddTemporaryKey(tc.k); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, err, tc.want)
		}
	}
	if err := f.keys.AddTemporaryKey(TemporaryKey{Key: pub, Expires: now.Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if err := f.keys.AddTemporaryKey(TemporaryKey{Key: pub, Expires: now.Add(time.Minute)}); !errors.Is(err, ErrTemporaryKeyExists) {
		t.Errorf("duplicate kid: %v", err)
	}
	for i := 1; i < MaxTemporaryKeys; i++ {
		_, p := tempKey(t, "iri-test-many-"+string(rune('a'+i%26))+strings.Repeat("x", i))
		if err := f.keys.AddTemporaryKey(TemporaryKey{Key: p, Expires: now.Add(time.Minute)}); err != nil {
			t.Fatalf("key %d: %v", i, err)
		}
	}
	_, p := tempKey(t, "iri-test-one-too-many")
	if err := f.keys.AddTemporaryKey(TemporaryKey{Key: p, Expires: now.Add(time.Minute)}); !errors.Is(err, ErrTemporaryKeyInvalid) {
		t.Errorf("key %d: %v, want a refusal", MaxTemporaryKeys+1, err)
	}
	// A temporary key does not verify a token of another algorithm.
	if _, ok := f.keys.temporaryCandidate("iri-test-r", "RS256"); ok {
		t.Error("an ES256 temporary key is a candidate for RS256")
	}
	if got := len(f.keys.TemporaryKeys()); got != MaxTemporaryKeys {
		t.Errorf("%d temporary keys, want %d", got, MaxTemporaryKeys)
	}
}
