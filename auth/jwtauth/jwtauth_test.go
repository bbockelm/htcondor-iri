package jwtauth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bbockelm/htcondor-iri/test/tokenissuer"
)

const aud = "https://iri.example.edu"

// clock is a settable test clock.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type fixture struct {
	iss       *tokenissuer.Issuer
	clk       *clock
	jwksHits  atomic.Int64
	discHits  atomic.Int64
	keys      *KeySource
	verifier  *Verifier
	serverURL string
}

func newFixture(t *testing.T, mod func(*KeySourceConfig, *Config)) *fixture {
	t.Helper()
	f := &fixture{clk: &clock{t: time.Unix(1_800_000_000, 0)}}
	iss, err := tokenissuer.New(tokenissuer.Options{Now: f.clk.Now})
	if err != nil {
		t.Fatal(err)
	}
	f.iss = iss
	h := iss.Handler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case tokenissuer.JWKSPath:
			f.jwksHits.Add(1)
		case tokenissuer.DiscoveryPath:
			f.discHits.Add(1)
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	iss.SetURL(srv.URL)
	f.serverURL = srv.URL
	kc := KeySourceConfig{
		DiscoveryURL:       srv.URL + tokenissuer.DiscoveryPath,
		Client:             srv.Client(),
		CacheTTL:           time.Hour,
		MinRefreshInterval: 30 * time.Second,
		Now:                f.clk.Now,
	}
	vc := Config{Issuer: srv.URL, Audiences: []string{aud}, Now: f.clk.Now}
	if mod != nil {
		mod(&kc, &vc)
	}
	f.keys, err = NewKeySource(kc)
	if err != nil {
		t.Fatal(err)
	}
	vc.Keys = f.keys
	f.verifier, err = New(vc)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fixture) token(t *testing.T, mod func(*tokenissuer.Token)) string {
	t.Helper()
	tok := tokenissuer.Token{Subject: "s", Audience: []string{aud}}
	if mod != nil {
		mod(&tok)
	}
	s, err := f.iss.Mint(tok)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func (f *fixture) verify(t *testing.T, raw string) error {
	t.Helper()
	_, err := f.verifier.Verify(context.Background(), raw)
	return err
}

func TestVerifyClaims(t *testing.T) {
	f := newFixture(t, nil)
	c, err := f.verifier.Verify(context.Background(), f.token(t, func(tok *tokenissuer.Token) {
		tok.ID = "j1"
		tok.Extra = map[string]any{"x": "y"}
	}))
	if err != nil {
		t.Fatal(err)
	}
	if c.Issuer != f.serverURL || c.Subject != "s" || c.ID != "j1" || len(c.Audience) != 1 || c.Audience[0] != aud {
		t.Fatalf("claims %+v", c)
	}
	if v, _ := c.String("x"); v != "y" {
		t.Fatalf("extra claim %q", v)
	}
}

func TestLeeway(t *testing.T) {
	f := newFixture(t, nil) // default leeway 30 s
	raw := f.token(t, func(tok *tokenissuer.Token) { tok.Lifetime = time.Minute })
	f.clk.Advance(time.Minute + 29*time.Second)
	if err := f.verify(t, raw); err != nil {
		t.Fatalf("within leeway after exp: %v", err)
	}
	f.clk.Advance(2 * time.Second)
	if err := f.verify(t, raw); !errors.Is(err, ErrExpired) {
		t.Fatalf("past leeway: %v, want ErrExpired", err)
	}

	nbf := f.token(t, func(tok *tokenissuer.Token) {
		tok.Extra = map[string]any{"nbf": f.clk.Now().Add(20 * time.Second).Unix()}
	})
	if err := f.verify(t, nbf); err != nil {
		t.Fatalf("nbf within leeway: %v", err)
	}
	nbf = f.token(t, func(tok *tokenissuer.Token) {
		tok.Extra = map[string]any{"nbf": f.clk.Now().Add(40 * time.Second).Unix()}
	})
	if err := f.verify(t, nbf); !errors.Is(err, ErrNotYetValid) {
		t.Fatalf("nbf past leeway: %v, want ErrNotYetValid", err)
	}
}

func TestNoLeeway(t *testing.T) {
	f := newFixture(t, func(_ *KeySourceConfig, c *Config) { c.Leeway = -1 })
	raw := f.token(t, func(tok *tokenissuer.Token) { tok.Lifetime = time.Minute })
	f.clk.Advance(time.Minute + time.Second)
	if err := f.verify(t, raw); !errors.Is(err, ErrExpired) {
		t.Fatalf("%v, want ErrExpired", err)
	}
}

func TestKeyRotation(t *testing.T) {
	f := newFixture(t, nil)
	old := f.token(t, nil)
	if err := f.verify(t, old); err != nil {
		t.Fatal(err)
	}
	if n := f.jwksHits.Load(); n != 1 {
		t.Fatalf("JWKS fetched %d times, want 1", n)
	}
	// The issuer rotates in a new key. A token signed with it has a kid
	// the cache has not seen, which forces one refetch.
	f.clk.Advance(time.Minute)
	oldKid := f.iss.ActiveKid()
	if _, err := f.iss.AddKey("ES256"); err != nil {
		t.Fatal(err)
	}
	if err := f.verify(t, f.token(t, nil)); err != nil {
		t.Fatalf("token from the rotated-in key: %v", err)
	}
	if n := f.jwksHits.Load(); n != 2 {
		t.Fatalf("JWKS fetched %d times, want 2", n)
	}
	// Tokens from the old key still verify while it is published.
	if err := f.verify(t, old); err != nil {
		t.Fatalf("old key while still published: %v", err)
	}
	// The issuer retires the old key; once the cache expires, tokens from
	// it are refused.
	if err := f.iss.RetireKey(oldKid); err != nil {
		t.Fatal(err)
	}
	f.clk.Advance(time.Hour)
	if err := f.verify(t, old); !errors.Is(err, ErrUnknownKey) {
		t.Fatalf("retired key: %v, want ErrUnknownKey", err)
	}
}

func TestUnknownKidRefetchIsRateLimited(t *testing.T) {
	f := newFixture(t, nil)
	if err := f.verify(t, f.token(t, nil)); err != nil {
		t.Fatal(err)
	}
	f.clk.Advance(time.Minute)
	for range 5 {
		if err := f.verify(t, f.token(t, func(tok *tokenissuer.Token) { tok.Bad = tokenissuer.UnknownKid })); !errors.Is(err, ErrUnknownKey) {
			t.Fatalf("%v, want ErrUnknownKey", err)
		}
	}
	if n := f.jwksHits.Load(); n != 2 {
		t.Fatalf("JWKS fetched %d times for 5 unknown-kid tokens, want 2 (initial + one refetch)", n)
	}
	f.clk.Advance(31 * time.Second)
	_ = f.verify(t, f.token(t, func(tok *tokenissuer.Token) { tok.Bad = tokenissuer.UnknownKid }))
	if n := f.jwksHits.Load(); n != 3 {
		t.Fatalf("JWKS fetched %d times after the interval, want 3", n)
	}
}

func TestCacheTTL(t *testing.T) {
	f := newFixture(t, nil)
	for range 3 {
		if err := f.verify(t, f.token(t, nil)); err != nil {
			t.Fatal(err)
		}
	}
	if n := f.jwksHits.Load(); n != 1 {
		t.Fatalf("JWKS fetched %d times within the TTL, want 1", n)
	}
	f.clk.Advance(time.Hour + time.Second)
	if err := f.verify(t, f.token(t, nil)); err != nil {
		t.Fatal(err)
	}
	if n := f.jwksHits.Load(); n != 2 {
		t.Fatalf("JWKS fetched %d times after the TTL, want 2", n)
	}
	if n := f.discHits.Load(); n != 2 {
		t.Fatalf("discovery fetched %d times, want 2", n)
	}
}

func TestStaleKeysSurviveFetchFailure(t *testing.T) {
	f := newFixture(t, nil)
	if err := f.verify(t, f.token(t, nil)); err != nil {
		t.Fatal(err)
	}
	// The issuer goes away after the TTL: the cached keys keep working.
	f.keys.cfg.Client = &http.Client{Transport: failingTransport{}}
	f.clk.Advance(2 * time.Hour)
	if err := f.verify(t, f.token(t, nil)); err != nil {
		t.Fatalf("cached keys after a failed refetch: %v", err)
	}
}

type failingTransport struct{}

func (failingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("down")
}

func TestNoKeysAvailable(t *testing.T) {
	f := newFixture(t, func(k *KeySourceConfig, _ *Config) { k.Client = &http.Client{Transport: failingTransport{}} })
	if err := f.verify(t, f.token(t, nil)); !errors.Is(err, ErrKeysUnusable) {
		t.Fatalf("%v, want ErrKeysUnusable", err)
	}
}

func TestExplicitJWKSURL(t *testing.T) {
	f := newFixture(t, func(k *KeySourceConfig, _ *Config) {
		k.JWKSURL = k.DiscoveryURL[:len(k.DiscoveryURL)-len(tokenissuer.DiscoveryPath)] + tokenissuer.JWKSPath
		k.DiscoveryURL = ""
	})
	if err := f.verify(t, f.token(t, nil)); err != nil {
		t.Fatal(err)
	}
	if n := f.discHits.Load(); n != 0 {
		t.Fatalf("discovery fetched %d times with an explicit JWKS URL", n)
	}
}

func TestAlgorithmAllowList(t *testing.T) {
	// Only RS256 configured: an ES256 token from a published key is refused.
	f := newFixture(t, func(_ *KeySourceConfig, c *Config) { c.Algorithms = []string{"RS256"} })
	if _, err := f.iss.AddKey("ES256"); err != nil {
		t.Fatal(err)
	}
	if err := f.verify(t, f.token(t, nil)); !errors.Is(err, ErrAlgorithm) {
		t.Fatalf("%v, want ErrAlgorithm", err)
	}
	// From discovery (RS256, ES256): accepted.
	f = newFixture(t, nil)
	if _, err := f.iss.AddKey("ES256"); err != nil {
		t.Fatal(err)
	}
	if err := f.verify(t, f.token(t, nil)); err != nil {
		t.Fatalf("ES256 advertised by discovery: %v", err)
	}
	for _, bad := range []string{"HS256", "HS384", "HS512", "none", "RS1"} {
		if _, err := New(Config{Issuer: "i", Audiences: []string{aud}, Keys: f.keys, Algorithms: []string{bad}}); err == nil {
			t.Errorf("New accepted algorithm %q", bad)
		}
	}
}

func TestBadTokensRefused(t *testing.T) {
	f := newFixture(t, nil)
	want := map[tokenissuer.Bad]error{
		tokenissuer.Expired:        ErrExpired,
		tokenissuer.NotYetValid:    ErrNotYetValid,
		tokenissuer.AlgNone:        ErrAlgorithm,
		tokenissuer.HS256PublicKey: ErrAlgorithm,
		tokenissuer.UnknownKid:     ErrUnknownKey,
		tokenissuer.WrongKey:       ErrSignature,
		tokenissuer.NoExpiry:       ErrNoExpiry,
	}
	for _, bad := range tokenissuer.BadKinds {
		w, ok := want[bad]
		if !ok {
			t.Fatalf("no expectation for %q", bad)
		}
		err := f.verify(t, f.token(t, func(tok *tokenissuer.Token) { tok.Bad = bad }))
		if !errors.Is(err, w) {
			t.Errorf("%s: %v, want %v", bad, err, w)
		}
	}
	for _, junk := range []string{"", "a.b", "a.b.c", "!!.!!.!!", "e30.e30.", "x.y.z.w"} {
		if err := f.verify(t, junk); err == nil {
			t.Errorf("%q accepted", junk)
		}
	}
}

func TestPeekIssuer(t *testing.T) {
	f := newFixture(t, nil)
	iss, err := PeekIssuer(f.token(t, nil))
	if err != nil || iss != f.serverURL {
		t.Fatalf("PeekIssuer = %q, %v", iss, err)
	}
	if _, err := PeekIssuer("garbage"); !errors.Is(err, ErrMalformed) {
		t.Fatalf("%v, want ErrMalformed", err)
	}
}

// Run with -race: concurrent verification across a key rotation.
func TestConcurrentVerify(t *testing.T) {
	f := newFixture(t, nil)
	first := f.token(t, nil)
	if _, err := f.iss.AddKey("RS256"); err != nil {
		t.Fatal(err)
	}
	second := f.token(t, nil)
	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for i := range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			raw := first
			if i%2 == 1 {
				raw = second
			}
			if _, err := f.verifier.Verify(context.Background(), raw); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}
