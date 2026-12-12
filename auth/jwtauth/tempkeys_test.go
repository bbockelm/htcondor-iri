package jwtauth

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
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
	return signAs(t, priv, f.serverURL, "alice-sub", exp, f.clk.Now())
}

// signAs signs a token for iss and the test audience with subject sub.
func signAs(t *testing.T, priv jose.JSONWebKey, iss, sub string, exp, now time.Time) string {
	t.Helper()
	sig, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: priv},
		(&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", priv.KeyID))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := jwt.Signed(sig).Claims(jwt.Claims{
		Issuer:   iss,
		Subject:  sub,
		Audience: jwt.Audience{aud},
		Expiry:   jwt.NewNumericDate(exp),
		IssuedAt: jwt.NewNumericDate(now),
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
	if err := f.keys.AddTemporaryKey(TemporaryKey{Subject: "alice-sub", Key: pub, Expires: expires, Note: "root@host"}); err != nil {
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
	if err := ks.AddTemporaryKey(TemporaryKey{Subject: "alice-sub", Key: pub, Expires: time.Now().Add(50 * time.Millisecond)}); err != nil {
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
	if err := f.keys.AddTemporaryKey(TemporaryKey{Subject: "alice-sub", Key: pub, Expires: exp}); err != nil {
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
	_, unprefixed := tempKey(t, "issuer-key-1")
	cases := []struct {
		name string
		k    TemporaryKey
		want error
	}{
		{"private key", TemporaryKey{Subject: "alice-sub", Key: priv, Expires: now.Add(time.Minute)}, ErrTemporaryKeyInvalid},
		{"no kid", TemporaryKey{Subject: "alice-sub", Key: noKid, Expires: now.Add(time.Minute)}, ErrTemporaryKeyInvalid},
		{"symmetric", TemporaryKey{Subject: "alice-sub", Key: jose.JSONWebKey{Key: []byte("secretsecretsecretsecretsecret!!"), KeyID: "h", Algorithm: "HS256"}, Expires: now.Add(time.Minute)}, ErrTemporaryKeyInvalid},
		{"encryption key", TemporaryKey{Subject: "alice-sub", Key: encKey, Expires: now.Add(time.Minute)}, ErrTemporaryKeyInvalid},
		{"expired", TemporaryKey{Subject: "alice-sub", Key: pub, Expires: now.Add(-time.Second)}, ErrTemporaryKeyInvalid},
		{"no subject", TemporaryKey{Key: pub, Expires: now.Add(time.Minute)}, ErrTemporaryKeyInvalid},
		{"kid without the prefix", TemporaryKey{Subject: "alice-sub", Key: unprefixed, Expires: now.Add(time.Minute)}, ErrTemporaryKeyInvalid},
	}
	for _, tc := range cases {
		if err := f.keys.AddTemporaryKey(tc.k); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, err, tc.want)
		}
	}
	if err := f.keys.AddTemporaryKey(TemporaryKey{Subject: "alice-sub", Key: pub, Expires: now.Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if err := f.keys.AddTemporaryKey(TemporaryKey{Subject: "alice-sub", Key: pub, Expires: now.Add(time.Minute)}); !errors.Is(err, ErrTemporaryKeyExists) {
		t.Errorf("duplicate kid: %v", err)
	}
	for i := 1; i < MaxTemporaryKeys; i++ {
		_, p := tempKey(t, "iri-test-many-"+string(rune('a'+i%26))+strings.Repeat("x", i))
		if err := f.keys.AddTemporaryKey(TemporaryKey{Subject: "alice-sub", Key: p, Expires: now.Add(time.Minute)}); err != nil {
			t.Fatalf("key %d: %v", i, err)
		}
	}
	_, p := tempKey(t, "iri-test-one-too-many")
	if err := f.keys.AddTemporaryKey(TemporaryKey{Subject: "alice-sub", Key: p, Expires: now.Add(time.Minute)}); !errors.Is(err, ErrTemporaryKeyInvalid) {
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

func TestTemporaryKeySubjectBound(t *testing.T) {
	f := newFixture(t, nil)
	priv, pub := tempKey(t, "iri-test-sub")
	exp := f.clk.Now().Add(time.Minute)
	if err := f.keys.AddTemporaryKey(TemporaryKey{Key: pub, Expires: exp, Subject: "alice-sub"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.verifier.Verify(context.Background(), signAs(t, priv, f.serverURL, "alice-sub", exp, f.clk.Now())); err != nil {
		t.Fatalf("the installed subject: %v", err)
	}
	for _, sub := range []string{"bob-sub", "", "alice-sub "} {
		_, err := f.verifier.Verify(context.Background(), signAs(t, priv, f.serverURL, sub, exp, f.clk.Now()))
		if !errors.Is(err, ErrTemporaryKeySubject) {
			t.Errorf("sub %q: %v, want ErrTemporaryKeySubject", sub, err)
		}
	}
}

func TestTemporaryKeyRemoveAndDrop(t *testing.T) {
	var logs syncBuffer
	f := newFixture(t, func(kc *KeySourceConfig, _ *Config) {
		kc.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	})
	exp := f.clk.Now().Add(time.Minute)
	priv, pub := tempKey(t, "iri-test-rm")
	_, pub2 := tempKey(t, "iri-test-rm2")
	_, pub3 := tempKey(t, "iri-test-rm3")
	for _, p := range []jose.JSONWebKey{pub, pub2, pub3} {
		if err := f.keys.AddTemporaryKey(TemporaryKey{Key: p, Expires: exp, Subject: "alice-sub"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.keys.RemoveTemporaryKey("iri-test-rm", "test"); err != nil {
		t.Fatal(err)
	}
	if err := f.verify(t, signWith(t, f, priv, exp)); !errors.Is(err, ErrUnknownKey) {
		t.Errorf("after removal: %v, want ErrUnknownKey", err)
	}
	if err := f.keys.RemoveTemporaryKey("iri-test-rm", "test"); !errors.Is(err, ErrTemporaryKeyUnknown) {
		t.Errorf("second removal: %v", err)
	}
	if n := f.keys.DropTemporaryKeys("disabled"); n != 2 || len(f.keys.TemporaryKeys()) != 0 {
		t.Errorf("dropped %d, left %d", n, len(f.keys.TemporaryKeys()))
	}
	if c := strings.Count(logs.String(), "temporary verification key removed"); c != 3 {
		t.Errorf("%d removals logged, want 3", c)
	}
}

// TestTemporaryKeyNeverShadowsIssuer: a kid the issuer publishes cannot be
// installed, and once the issuer publishes an installed kid its key wins.
func TestTemporaryKeyNeverShadowsIssuer(t *testing.T) {
	issPriv, issPub := tempKey(t, "iri-test-shared")
	var mu sync.Mutex
	published := []jose.JSONWebKey{}
	srv := httptestJWKS(t, func() []jose.JSONWebKey {
		mu.Lock()
		defer mu.Unlock()
		return published
	})
	ks, err := NewKeySource(KeySourceConfig{JWKSURL: srv, MinRefreshInterval: time.Nanosecond})
	if err != nil {
		t.Fatal(err)
	}
	v, err := New(Config{Issuer: "https://idp.example.net", Audiences: []string{aud}, Keys: ks})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	now := time.Now()
	exp := now.Add(time.Minute)

	tempPriv, tempPub := tempKey(t, "iri-test-shared")
	if err := ks.AddTemporaryKey(TemporaryKey{Key: tempPub, Expires: exp, Subject: "alice-sub"}); err != nil {
		t.Fatal(err)
	}
	tempTok := signAs(t, tempPriv, "https://idp.example.net", "alice-sub", exp, now)
	if c, err := v.Verify(ctx, tempTok); err != nil || c.TemporaryKey != "iri-test-shared" {
		t.Fatalf("temporary key before the issuer publishes its kid: %+v %v", c, err)
	}

	// The issuer now publishes the same kid; a refetch caches it.
	mu.Lock()
	published = []jose.JSONWebKey{issPub}
	mu.Unlock()
	if _, err := ks.Keys(ctx, "unknown-kid-forces-refetch", "ES256"); !errors.Is(err, ErrUnknownKey) {
		t.Fatalf("refetch: %v", err)
	}
	if _, err := v.Verify(ctx, tempTok); !errors.Is(err, ErrSignature) {
		t.Errorf("token of the temporary key once the issuer publishes its kid: %v, want ErrSignature", err)
	}
	c, err := v.Verify(ctx, signAs(t, issPriv, "https://idp.example.net", "bob-sub", exp, now))
	if err != nil || c.TemporaryKey != "" {
		t.Errorf("the issuer's token: %+v %v", c, err)
	}

	// And a kid in the cached key set cannot be installed.
	_, again := tempKey(t, "iri-test-shared")
	if err := ks.RemoveTemporaryKey("iri-test-shared", "test"); err != nil {
		t.Fatal(err)
	}
	if err := ks.AddTemporaryKey(TemporaryKey{Key: again, Expires: exp, Subject: "alice-sub"}); !errors.Is(err, ErrTemporaryKeyShadows) {
		t.Errorf("installing a published kid: %v, want ErrTemporaryKeyShadows", err)
	}
}

// httptestJWKS serves keys() as a JWKS and returns its URL.
func httptestJWKS(t *testing.T, keys func() []jose.JSONWebKey) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: keys()})
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}
