package auth_test

import (
	"context"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/bbockelm/htcondor-iri/auth"
	"github.com/bbockelm/htcondor-iri/auth/jwtauth"
	"github.com/bbockelm/htcondor-iri/principal"
	"github.com/bbockelm/htcondor-iri/test/tokenissuer"
)

// links is a link table: issuer+" "+subject -> account.
type links struct {
	m     map[string]string
	fail  error
	calls atomic.Int64
}

func (l *links) LinkedUser(_ context.Context, iss, sub string) (string, bool, error) {
	l.calls.Add(1)
	if l.fail != nil {
		return "", false, l.fail
	}
	u, ok := l.m[iss+" "+sub]
	return u, ok, nil
}

// TestLinkMappingOrder: an oidc provider maps through its mapfile, then
// links, then the mapping service; an amsc_keycard provider through its
// project map (whose allowed_sub refusals stand), then links, then the
// service. Links count only with LINKS = true; a link or a service answer
// naming a reserved account is refused; unreadable links are
// ErrUnavailable, not a plain refusal.
func TestLinkMappingOrder(t *testing.T) {
	w := newWorld(t)
	var calls atomic.Int64
	svc := httptest.NewTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		rw.Header().Set("Content-Type", "application/json")
		_, _ = rw.Write([]byte(`{"user":"svcmapped"}`))
	}))
	defer svc.Close()
	dir := t.TempDir()
	ca := filepath.Join(dir, "svc-ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: svc.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	projects := filepath.Join(dir, "projects.yaml")
	if err := os.WriteFile(projects, []byte("project_mapping:\n  proj-a:\n    local_user: alice\n  proj-b:\n    local_user: bob\n    allowed_sub: [only-this]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	w.knobs["IRI_AUTH_amsc_PROJECT_MAP"] = projects
	for _, p := range []string{"cilogon", "amsc"} {
		w.knobs["IRI_AUTH_"+p+"_LINKS"] = "true"
		w.knobs["IRI_AUTH_"+p+"_MAPPING_URL"] = svc.URL + "/map"
		w.knobs["IRI_AUTH_"+p+"_MAPPING_CA_FILE"] = ca
		w.knobs["IRI_AUTH_"+p+"_MAPPING_CACHE_TTL"] = "0"
		w.knobs["IRI_AUTH_"+p+"_MAPPING_NEGATIVE_CACHE_TTL"] = "0"
	}
	w.knobs["QUEUE_SUPER_USERS"] = "root, condor, superuser@example.org"
	oi, ai := w.oidcIss.URL(), w.amscIss.URL()
	l := &links{m: map[string]string{
		oi + " sub-1":      "linked-bob",     // the mapfile maps sub-1 to bob first
		oi + " sub-linked": "carol",          // only a link
		oi + " sub-root":   "root",           // a link to a reserved account
		oi + " sub-super":  "superuser",      // a QUEUE_SUPER_USERS account
		ai + " k-linked":   "dave",           // a Keycard identity
		ai + " k-proj":     "not-the-map",    // its project is in the map
		ai + " k-denied":   "allowed-anyway", // proj-b refuses this sub
	}}
	c := w.chain(t, auth.WithLinks(l))
	ctx := context.Background()
	oidcTok := func(sub string) string {
		return mint(t, w.oidcIss, tokenissuer.Token{Subject: sub, Audience: []string{aud}})
	}
	keycard := func(sub, project string) string { return mint(t, w.amscIss, tokenissuer.Keycard(sub, project, aud)) }

	cases := []struct {
		name, tok, want string
	}{
		{"oidc mapfile before links", oidcTok("sub-1"), "bob"},
		{"oidc link", oidcTok("sub-linked"), "carol"},
		{"oidc service after links", oidcTok("sub-none"), "svcmapped"},
		{"keycard project map before links", keycard("k-proj", "proj-a"), "alice"},
		{"keycard link for an unlisted project", keycard("k-linked", "proj-z"), "dave"},
		{"keycard service after links", keycard("k-none", "proj-z"), "svcmapped"},
	}
	for _, cs := range cases {
		p, err := c.Authenticate(ctx, cs.tok)
		if err != nil || p.LocalUser != cs.want {
			t.Errorf("%s: %+v %v, want %s", cs.name, p, err, cs.want)
		}
	}
	for name, tok := range map[string]string{
		"keycard allowed_sub refusal stands": keycard("k-denied", "proj-b"),
		"link to root":                       oidcTok("sub-root"),
		"link to a queue super user":         oidcTok("sub-super"),
	} {
		if p, err := c.Authenticate(ctx, tok); err == nil {
			t.Errorf("%s: accepted as %s", name, p.LocalUser)
		}
	}

	// A service answer naming a reserved account is refused.
	svc.Config.Handler = http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		rw.Header().Set("Content-Type", "application/json")
		_, _ = rw.Write([]byte(`{"user":"superuser"}`))
	})
	if p, err := c.Authenticate(ctx, oidcTok("sub-other")); err == nil {
		t.Errorf("service naming a queue super user: accepted as %s", p.LocalUser)
	}

	// Unreadable links: ErrUnavailable.
	l.fail = errors.New("htcondordb down")
	if _, err := c.Authenticate(ctx, oidcTok("sub-linked")); !errors.Is(err, principal.ErrUnavailable) {
		t.Errorf("links down: %v", err)
	}
	l.fail = nil

	// LINKS = false: the links are not read.
	svc.Config.Handler = http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		rw.Header().Set("Content-Type", "application/json")
		_, _ = rw.Write([]byte(`{"user":"svcmapped"}`))
	})
	w.knobs["IRI_AUTH_cilogon_LINKS"] = "false"
	before := l.calls.Load()
	if p, err := w.chain(t, auth.WithLinks(l)).Authenticate(ctx, oidcTok("sub-linked")); err != nil || p.LocalUser != "svcmapped" {
		t.Errorf("LINKS false: %+v %v", p, err)
	}
	if l.calls.Load() != before {
		t.Error("links read with LINKS = false")
	}
	if calls.Load() == 0 {
		t.Fatal("the mapping service was never asked")
	}
}

// TestLinkSettings: the LINK_* knobs and their defaults.
func TestLinkSettings(t *testing.T) {
	w := newWorld(t)
	w.knobs["IRI_AUTH_cilogon_LINKS"] = "true"
	w.knobs["IRI_AUTH_cilogon_LINK_CLIENT_ID"] = "link-client"
	w.knobs["IRI_AUTH_cilogon_LINK_TOKEN_MAX_AGE"] = "120"
	w.knobs["IRI_AUTH_cilogon_LINK_AUDIENCE"] = "https://iri.example.edu/link"
	c := w.chain(t)
	ls, ok := c.LinkSettings("CILOGON")
	if !ok || !ls.Enabled || ls.ClientID != "link-client" || ls.TokenMaxAge.Seconds() != 120 || ls.MaxAge.Seconds() != 300 ||
		!ls.RequireAuthTime || ls.Audience != "https://iri.example.edu/link" || ls.Issuer != w.oidcIss.URL() || ls.Leeway != jwtauth.DefaultLeeway {
		t.Errorf("settings %+v", ls)
	}
	if got := c.Linkable(); len(got) != 1 || got[0].Provider != "cilogon" {
		t.Errorf("linkable %+v", got)
	}
	if _, ok := c.Prover("cilogon"); !ok {
		t.Error("no prover for cilogon")
	}
	// A proof token: the provider's checks with the link audience; the
	// API audience is not one.
	p, _ := c.Prover("cilogon")
	ok1 := mint(t, w.oidcIss, tokenissuer.Token{Subject: "s", Audience: []string{"https://iri.example.edu/link"}})
	if _, err := p.VerifyProof(context.Background(), ok1, []string{ls.Audience}); err != nil {
		t.Errorf("link-audience proof: %v", err)
	}
	if _, err := p.VerifyProof(context.Background(), mint(t, w.oidcIss, tokenissuer.Token{Subject: "s", Audience: []string{aud}}), []string{ls.Audience}); err == nil {
		t.Error("an API-audience token proved a link")
	}
	// The link audience is not accepted at the API.
	if _, err := c.Authenticate(context.Background(), ok1); err == nil {
		t.Error("a link-audience token was accepted at the API")
	}
}

// TestHTCondorAPIProvider: an htcondor_api provider is a login provider:
// it accepts no bearer token, and the bearer knobs are errors on it.
func TestHTCondorAPIProvider(t *testing.T) {
	knobs := map[string]string{
		"IRI_AUTH_PROVIDERS":         "site",
		"IRI_AUTH_site_TYPE":         "htcondor_api",
		"IRI_AUTH_site_ISSUER":       "https://ap.example.org",
		"IRI_AUTH_site_HTTP_TIMEOUT": "3",
	}
	c, err := auth.FromConfig(lookup(knobs))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := c.Provider("site"); !ok {
		t.Fatal("no provider site")
	}
	if _, ok := c.Prover("site"); ok {
		t.Error("an htcondor_api provider proves links")
	}
	for _, k := range []string{"AUDIENCE", "MAPFILE", "MAPPING_URL", "PROJECT_MAP", "LINKS"} {
		bad := map[string]string{}
		for kk, v := range knobs {
			bad[kk] = v
		}
		bad["IRI_AUTH_site_"+k] = "x"
		if _, err := auth.FromConfig(lookup(bad)); err == nil {
			t.Errorf("%s on an htcondor_api provider was accepted", k)
		}
	}
}
