package oidc_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"github.com/bbockelm/htcondor-iri/auth/jwtauth"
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
		{"wrong iss", "literal-sub", func(t *tokenissuer.Token) { t.Issuer = "https://evil.example.org" }, jwtauth.ErrIssuer},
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
		"no issuer":       {Audiences: []string{aud}, Mapfile: mf},
		"no audience":     {Issuer: "https://i", Mapfile: mf},
		"no mapfile":      {Issuer: "https://i", Audiences: []string{aud}},
		"missing mapfile": {Issuer: "https://i", Audiences: []string{aud}, Mapfile: mf + ".nope"},
		"HS256":           {Issuer: "https://i", Audiences: []string{aud}, Mapfile: mf, Algorithms: []string{"HS256"}},
	}
	for name, cfg := range cases {
		if _, err := oidc.New(cfg); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
