package oidc_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bbockelm/htcondor-iri/auth/jwtauth"
	"github.com/bbockelm/htcondor-iri/auth/mapcallout"
	"github.com/bbockelm/htcondor-iri/auth/oidc"
	"github.com/bbockelm/htcondor-iri/principal"
	"github.com/bbockelm/htcondor-iri/test/tokenissuer"
)

const aud = "https://iri.example.edu"

type env struct {
	iss     *tokenissuer.Server
	auth    *oidc.Authenticator
	mapfile string
}

func setup(t *testing.T, mod func(*oidc.Config)) *env {
	t.Helper()
	e := &env{iss: tokenissuer.Start(t, tokenissuer.Options{}, true)}
	q := regexp.QuoteMeta(e.iss.URL())
	q = regexp.MustCompile(`/`).ReplaceAllString(q, `\/`)
	content := fmt.Sprintf(`# test mapfile
SCITOKENS "%s,literal-sub" alice
SCITOKENS /^%s,user-([a-z]+)$/ \1
OIDC "%s,other-method" mallory
`, e.iss.URL(), q, e.iss.URL())
	e.mapfile = filepath.Join(t.TempDir(), "map")
	if err := os.WriteFile(e.mapfile, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := oidc.Config{
		Name:       "cilogon",
		Issuer:     e.iss.URL(),
		Audiences:  []string{aud},
		Mapfile:    e.mapfile,
		HTTPClient: e.iss.Client(),
	}
	if mod != nil {
		mod(&cfg)
	}
	a, err := oidc.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	e.auth = a
	return e
}

func (e *env) mint(t *testing.T, sub string, mod func(*tokenissuer.Token)) string {
	t.Helper()
	tok := tokenissuer.Token{Subject: sub, Audience: []string{aud}}
	if mod != nil {
		mod(&tok)
	}
	s, err := e.iss.Mint(tok)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestMapped(t *testing.T) {
	e := setup(t, nil)
	cases := map[string]string{"literal-sub": "alice", "user-bob": "bob"}
	for sub, user := range cases {
		p, err := e.auth.Authenticate(context.Background(), e.mint(t, sub, nil))
		if err != nil {
			t.Fatalf("%s: %v", sub, err)
		}
		want := principal.Principal{LocalUser: user, Provider: "cilogon", Issuer: e.iss.URL(), Subject: sub}
		if p != want {
			t.Fatalf("%s: got %+v, want %+v", sub, p, want)
		}
	}
}

func TestMapfileMethod(t *testing.T) {
	e := setup(t, func(c *oidc.Config) { c.MapfileMethod = "OIDC" })
	p, err := e.auth.Authenticate(context.Background(), e.mint(t, "other-method", nil))
	if err != nil || p.LocalUser != "mallory" {
		t.Fatalf("%+v, %v", p, err)
	}
	if _, err := e.auth.Authenticate(context.Background(), e.mint(t, "literal-sub", nil)); !errors.Is(err, oidc.ErrUnmapped) {
		t.Fatalf("SCITOKENS line used under method OIDC: %v", err)
	}
}

func TestRefused(t *testing.T) {
	e := setup(t, nil)
	cases := []struct {
		name string
		sub  string
		mod  func(*tokenissuer.Token)
		want error
	}{
		{"unmapped sub", "nobody", nil, oidc.ErrUnmapped},
		{"regex does not match", "user-BOB", nil, oidc.ErrUnmapped},
		{"other method's line", "other-method", nil, oidc.ErrUnmapped},
		{"no sub", "", nil, oidc.ErrMissingSubject},
		{"expired", "literal-sub", func(t *tokenissuer.Token) { t.Bad = tokenissuer.Expired }, jwtauth.ErrExpired},
		{"not yet valid", "literal-sub", func(t *tokenissuer.Token) { t.Bad = tokenissuer.NotYetValid }, jwtauth.ErrNotYetValid},
		{"wrong iss", "literal-sub", func(t *tokenissuer.Token) { t.Issuer = "https://elsewhere.example.org" }, jwtauth.ErrIssuer},
		{"aud superset", "literal-sub", func(t *tokenissuer.Token) { t.Audience = []string{aud, "x"} }, jwtauth.ErrAudience},
		{"alg none", "literal-sub", func(t *tokenissuer.Token) { t.Bad = tokenissuer.AlgNone }, jwtauth.ErrAlgorithm},
		{"HS256 with the public key", "literal-sub", func(t *tokenissuer.Token) { t.Bad = tokenissuer.HS256PublicKey }, jwtauth.ErrAlgorithm},
		{"unknown kid", "literal-sub", func(t *tokenissuer.Token) { t.Bad = tokenissuer.UnknownKid }, jwtauth.ErrUnknownKey},
		{"known kid, wrong key", "literal-sub", func(t *tokenissuer.Token) { t.Bad = tokenissuer.WrongKey }, jwtauth.ErrSignature},
	}
	ran := 0
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p, err := e.auth.Authenticate(context.Background(), e.mint(t, c.sub, c.mod))
			if err == nil {
				t.Fatalf("accepted: %+v", p)
			}
			if !errors.Is(err, c.want) {
				t.Fatalf("error %v, want %v", err, c.want)
			}
			ran++
		})
	}
	if ran != len(cases) {
		t.Fatalf("ran %d of %d", ran, len(cases))
	}
}

func TestMapfileReloads(t *testing.T) {
	e := setup(t, nil)
	raw := e.mint(t, "newcomer", nil)
	if _, err := e.auth.Authenticate(context.Background(), raw); !errors.Is(err, oidc.ErrUnmapped) {
		t.Fatalf("before: %v", err)
	}
	line := fmt.Sprintf("SCITOKENS \"%s,newcomer\" nina\n", e.iss.URL())
	if err := os.WriteFile(e.mapfile, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(time.Minute)
	if err := os.Chtimes(e.mapfile, future, future); err != nil {
		t.Fatal(err)
	}
	p, err := e.auth.Authenticate(context.Background(), raw)
	if err != nil || p.LocalUser != "nina" {
		t.Fatalf("after: %+v, %v", p, err)
	}
}

func TestNewRefusesBadConfig(t *testing.T) {
	mf := filepath.Join(t.TempDir(), "m")
	if err := os.WriteFile(mf, []byte("SCITOKENS a b\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := map[string]oidc.Config{
		"no issuer":                 {Audiences: []string{aud}, Mapfile: mf},
		"no audience":               {Issuer: "https://i", Mapfile: mf},
		"no mapfile and no callout": {Issuer: "https://i", Audiences: []string{aud}},
		"missing mapfile":           {Issuer: "https://i", Audiences: []string{aud}, Mapfile: mf + ".nope"},
		"HS256":                     {Issuer: "https://i", Audiences: []string{aud}, Mapfile: mf, Algorithms: []string{"HS256"}},
	}
	for name, cfg := range cases {
		if _, err := oidc.New(cfg); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// mappingService answers {"user": users[sub]}, or null, and counts requests.
func mappingService(t *testing.T, users map[string]string, status int) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var n atomic.Int64
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		if status != http.StatusOK {
			http.Error(w, "down", status)
			return
		}
		var req struct {
			Issuer  string         `json:"issuer"`
			Subject string         `json:"subject"`
			Claims  map[string]any `json:"claims"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		u, ok := users[req.Issuer+","+req.Subject]
		if email, _ := req.Claims["email"].(string); email != "" {
			u, ok = users["email:"+email]
		}
		w.Header().Set("Content-Type", "application/json")
		if !ok {
			_, _ = w.Write([]byte(`{"user":null}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"user": u})
	}))
	t.Cleanup(srv.Close)
	return srv, &n
}

func callout(t *testing.T, srv *httptest.Server, claims ...string) *mapcallout.Client {
	t.Helper()
	c, err := mapcallout.New(mapcallout.Config{
		Provider: "cilogon", URL: srv.URL + "/map", Claims: claims, HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// TestMapfileThenCallout: the mapfile answers first; the service is asked
// only for identities the mapfile does not map.
func TestMapfileThenCallout(t *testing.T) {
	var calls *atomic.Int64
	e := setup(t, func(c *oidc.Config) {
		var srv *httptest.Server
		srv, calls = mappingService(t, map[string]string{
			c.Issuer + ",literal-sub": "mallory", // the mapfile says alice, and wins
			c.Issuer + ",callout-sub": "carol",
		}, http.StatusOK)
		c.Callout = callout(t, srv)
	})
	cases := []struct {
		sub, user string
		calls     int64 // total requests to the service after this case
	}{
		{"literal-sub", "alice", 0},
		{"user-bob", "bob", 0},
		{"callout-sub", "carol", 1},
	}
	for _, c := range cases {
		p, err := e.auth.Authenticate(context.Background(), e.mint(t, c.sub, nil))
		if err != nil || p.LocalUser != c.user {
			t.Fatalf("%s: %+v %v, want %s", c.sub, p, err, c.user)
		}
		if calls.Load() != c.calls {
			t.Fatalf("%s: %d service requests, want %d", c.sub, calls.Load(), c.calls)
		}
	}
	if _, err := e.auth.Authenticate(context.Background(), e.mint(t, "nobody", nil)); !errors.Is(err, oidc.ErrUnmapped) {
		t.Fatalf("unmapped by both: %v", err)
	}
}

func TestCalloutOnly(t *testing.T) {
	iss := tokenissuer.Start(t, tokenissuer.Options{}, true)
	srv, _ := mappingService(t, map[string]string{"email:carol@example.edu": "carol"}, http.StatusOK)
	a, err := oidc.New(oidc.Config{
		Name: "cilogon", Issuer: iss.URL(), Audiences: []string{aud}, HTTPClient: iss.Client(),
		Callout: callout(t, srv, "email"),
	})
	if err != nil {
		t.Fatal(err)
	}
	tok, err := iss.Mint(tokenissuer.Token{Subject: "s1", Audience: []string{aud}, Extra: map[string]any{"email": "carol@example.edu"}})
	if err != nil {
		t.Fatal(err)
	}
	p, err := a.Authenticate(context.Background(), tok)
	want := principal.Principal{LocalUser: "carol", Provider: "cilogon", Issuer: iss.URL(), Subject: "s1"}
	if err != nil || p != want {
		t.Fatalf("got %+v %v, want %+v", p, err, want)
	}
	// A token the issuer did not sign never reaches the service.
	bad, err := iss.Mint(tokenissuer.Token{Subject: "s1", Audience: []string{aud}, Bad: tokenissuer.WrongKey,
		Extra: map[string]any{"email": "carol@example.edu"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Authenticate(context.Background(), bad); !errors.Is(err, jwtauth.ErrSignature) {
		t.Fatalf("forged token: %v", err)
	}
}

func TestCalloutFailureRefuses(t *testing.T) {
	e := setup(t, func(c *oidc.Config) {
		srv, _ := mappingService(t, nil, http.StatusBadGateway)
		c.Callout = callout(t, srv)
	})
	// The mapfile still maps without the service.
	if p, err := e.auth.Authenticate(context.Background(), e.mint(t, "literal-sub", nil)); err != nil || p.LocalUser != "alice" {
		t.Fatalf("mapfile identity with the service down: %+v %v", p, err)
	}
	_, err := e.auth.Authenticate(context.Background(), e.mint(t, "callout-sub", nil))
	if !errors.Is(err, mapcallout.ErrService) {
		t.Fatalf("service down: %v, want ErrService", err)
	}
}
