package jwtauth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bbockelm/htcondor-iri/test/tokenissuer"
)

// TestReview_DiscoveryOutageIsRateLimited: once the cached discovery
// document is older than the cache TTL and the issuer's discovery endpoint
// is failing, every Verify refetches the document (algorithms() and
// jwksURL() both call Discovery, and a failed refetch does not reset the
// clock), so each request waits on the issuer for up to the HTTP timeout.
// Expected: refetches during an outage obey MinRefreshInterval like JWKS
// refetches do — at most one or two for a burst of requests at one instant.
func TestReview_DiscoveryOutageIsRateLimited(t *testing.T) {
	clk := &clock{t: time.Unix(1_800_000_000, 0)}
	iss, err := tokenissuer.New(tokenissuer.Options{Now: clk.Now})
	if err != nil {
		t.Fatal(err)
	}
	var failing atomic.Bool
	var discHits atomic.Int64
	h := iss.Handler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == tokenissuer.DiscoveryPath {
			discHits.Add(1)
			if failing.Load() {
				http.Error(w, "down", http.StatusBadGateway)
				return
			}
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	iss.SetURL(srv.URL)
	keys, err := NewKeySource(KeySourceConfig{
		DiscoveryURL: srv.URL + tokenissuer.DiscoveryPath, Client: srv.Client(),
		CacheTTL: time.Hour, MinRefreshInterval: 30 * time.Second, Now: clk.Now,
	})
	if err != nil {
		t.Fatal(err)
	}
	v, err := New(Config{Issuer: srv.URL, Audiences: []string{aud}, Keys: keys, Now: clk.Now})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := v.Verify(ctx, mustMint(t, iss)); err != nil {
		t.Fatal(err)
	}

	clk.Advance(2 * time.Hour)
	failing.Store(true)
	before := discHits.Load()
	for range 10 {
		// Tokens still verify from the cached keys; only the fetch count matters.
		_, _ = v.Verify(ctx, mustMint(t, iss))
	}
	if n := discHits.Load() - before; n > 2 {
		t.Errorf("10 requests during a discovery outage made %d discovery fetches; want them rate-limited", n)
	}
}

func mustMint(t *testing.T, iss *tokenissuer.Issuer) string {
	t.Helper()
	s, err := iss.Mint(tokenissuer.Token{Subject: "s", Audience: []string{aud}})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// TestReview_UnreachableIssuerIsRateLimited: before any key set has been
// fetched (an issuer unreachable when the server starts), every token
// naming the issuer — forged ones included, since nothing is verified yet —
// makes the server fetch the discovery document and JWKS again. Expected:
// fetch attempts obey MinRefreshInterval whether or not a key set is
// cached.
func TestReview_UnreachableIssuerIsRateLimited(t *testing.T) {
	clk := &clock{t: time.Unix(1_800_000_000, 0)}
	iss, err := tokenissuer.New(tokenissuer.Options{Now: clk.Now})
	if err != nil {
		t.Fatal(err)
	}
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Error(w, "down", http.StatusBadGateway)
	}))
	t.Cleanup(srv.Close)
	iss.SetURL(srv.URL)
	keys, err := NewKeySource(KeySourceConfig{
		DiscoveryURL: srv.URL + tokenissuer.DiscoveryPath, Client: srv.Client(),
		CacheTTL: time.Hour, MinRefreshInterval: 30 * time.Second, Now: clk.Now,
	})
	if err != nil {
		t.Fatal(err)
	}
	v, err := New(Config{Issuer: srv.URL, Audiences: []string{aud}, Keys: keys, Now: clk.Now})
	if err != nil {
		t.Fatal(err)
	}
	for range 10 {
		if _, err := v.Verify(context.Background(), mustMint(t, iss)); err == nil {
			t.Fatal("verified with no keys")
		}
	}
	if n := hits.Load(); n > 2 {
		t.Errorf("10 requests while the issuer is unreachable made %d fetches; want them rate-limited", n)
	}
}
