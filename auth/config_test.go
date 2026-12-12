package auth_test

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bbockelm/htcondor-iri/auth"
	"github.com/bbockelm/htcondor-iri/auth/amsc"
	"github.com/bbockelm/htcondor-iri/auth/jwtauth"
	"github.com/bbockelm/htcondor-iri/auth/mapcallout"
	"github.com/bbockelm/htcondor-iri/auth/oidc"
	"github.com/bbockelm/htcondor-iri/test/tokenissuer"
)

const aud = "https://iri.example.edu"

// lookup is a case-insensitive knob table, as HTCondor configuration is.
func lookup(m map[string]string) auth.Lookup {
	return func(name string) (string, bool) {
		for k, v := range m {
			if strings.EqualFold(k, name) {
				return v, true
			}
		}
		return "", false
	}
}

type world struct {
	amscIss, oidcIss *tokenissuer.Server
	dnsbl            *tokenissuer.DNSBL
	knobs            map[string]string
	caFile           string
}

func newWorld(t *testing.T) *world {
	t.Helper()
	w := &world{
		amscIss: tokenissuer.Start(t, tokenissuer.Options{}, true),
		oidcIss: tokenissuer.Start(t, tokenissuer.Options{}, true),
		dnsbl:   tokenissuer.NewDNSBL("revoked.test"),
	}
	dir := t.TempDir()
	projects := filepath.Join(dir, "projects.yaml")
	if err := os.WriteFile(projects, []byte("project_mapping:\n  proj-a:\n    local_user: alice\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mf := filepath.Join(dir, "cilogon.map")
	if err := os.WriteFile(mf, fmt.Appendf(nil, "SCITOKENS \"%s,sub-1\" bob\n", w.oidcIss.URL()), 0o600); err != nil {
		t.Fatal(err)
	}
	// Both test issuers' TLS certificates, for CA_FILE.
	w.caFile = filepath.Join(dir, "ca.pem")
	var pem []byte
	for _, s := range []*tokenissuer.Server{w.amscIss, w.oidcIss} {
		pem = append(pem, s.CertPEM()...)
	}
	if err := os.WriteFile(w.caFile, pem, 0o600); err != nil {
		t.Fatal(err)
	}
	w.knobs = map[string]string{
		"IRI_AUTH_PROVIDERS":            "amsc, cilogon",
		"IRI_AUTH_amsc_TYPE":            "amsc_keycard",
		"IRI_AUTH_amsc_ISSUER":          w.amscIss.URL(),
		"IRI_AUTH_amsc_AUDIENCE":        aud,
		"IRI_AUTH_amsc_PROJECT_MAP":     projects,
		"IRI_AUTH_amsc_CA_FILE":         w.caFile,
		"IRI_AUTH_amsc_REVOCATION_ZONE": "revoked.test",
		"IRI_AUTH_cilogon_TYPE":         "oidc",
		"IRI_AUTH_cilogon_ISSUER":       w.oidcIss.URL(),
		"IRI_AUTH_cilogon_AUDIENCE":     aud + " https://other.example.edu",
		"IRI_AUTH_cilogon_MAPFILE":      mf,
		"IRI_AUTH_cilogon_CA_FILE":      w.caFile,
	}
	return w
}

func (w *world) chain(t *testing.T, opts ...auth.Option) *auth.Chain {
	t.Helper()
	c, err := auth.FromConfig(lookup(w.knobs), append([]auth.Option{auth.WithResolver(w.dnsbl)}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func mint(t *testing.T, s *tokenissuer.Server, tok tokenissuer.Token) string {
	t.Helper()
	raw, err := s.Mint(tok)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestChainRoutesByIssuer(t *testing.T) {
	w := newWorld(t)
	c := w.chain(t)
	if got := c.Providers(); !slices.Equal(got, []string{"amsc", "cilogon"}) {
		t.Fatalf("Providers() = %v", got)
	}
	p, err := c.Authenticate(context.Background(), mint(t, w.amscIss, tokenissuer.Keycard("auid-1", "proj-a", aud)))
	if err != nil {
		t.Fatal(err)
	}
	if p.Provider != "amsc" || p.LocalUser != "alice" || p.Project != "proj-a" {
		t.Fatalf("amsc principal %+v", p)
	}
	p, err = c.Authenticate(context.Background(), mint(t, w.oidcIss, tokenissuer.Token{Subject: "sub-1", Audience: []string{aud}}))
	if err != nil {
		t.Fatal(err)
	}
	if p.Provider != "cilogon" || p.LocalUser != "bob" {
		t.Fatalf("oidc principal %+v", p)
	}
	stranger := tokenissuer.Start(t, tokenissuer.Options{}, false)
	_, err = c.Authenticate(context.Background(), mint(t, stranger, tokenissuer.Keycard("auid-1", "proj-a", aud)))
	if !errors.Is(err, auth.ErrUnknownIssuer) {
		t.Fatalf("unknown issuer: %v", err)
	}
	if _, err := c.Authenticate(context.Background(), "not-a-jwt"); err == nil {
		t.Fatal("garbage accepted")
	}
}

// A token claiming one provider's issuer but signed by another's key is
// refused: the chain's routing by unverified iss grants nothing.
func TestChainIssuerSpoof(t *testing.T) {
	w := newWorld(t)
	c := w.chain(t)
	tok := tokenissuer.Keycard("auid-1", "proj-a", aud)
	tok.Issuer = w.amscIss.URL()
	_, err := c.Authenticate(context.Background(), mint(t, w.oidcIss, tok))
	if !errors.Is(err, jwtauth.ErrUnknownKey) && !errors.Is(err, jwtauth.ErrSignature) {
		t.Fatalf("spoofed iss: %v", err)
	}
}

func TestKnobsReachAuthenticators(t *testing.T) {
	w := newWorld(t)
	tok := tokenissuer.Keycard("auid-1", "proj-a", aud)
	tok.OmitID = true
	raw := mint(t, w.amscIss, tok)
	if _, err := w.chain(t).Authenticate(context.Background(), raw); !errors.Is(err, amsc.ErrRevocationUnchecked) {
		t.Fatalf("no jti, check on: %v", err)
	}
	w.knobs["IRI_AUTH_amsc_REVOCATION_CHECK"] = "false"
	if _, err := w.chain(t).Authenticate(context.Background(), raw); err != nil {
		t.Fatalf("no jti, REVOCATION_CHECK=false: %v", err)
	}

	w.knobs["IRI_AUTH_amsc_REVOCATION_CHECK"] = "true"
	w.dnsbl.FailWith(tokenissuer.ErrResolverDown)
	good := mint(t, w.amscIss, tokenissuer.Keycard("auid-1", "proj-a", aud))
	if _, err := w.chain(t).Authenticate(context.Background(), good); err != nil {
		t.Fatalf("resolver down, default fail-open: %v", err)
	}
	w.knobs["IRI_AUTH_amsc_REVOCATION_FAIL_OPEN"] = "no"
	if _, err := w.chain(t).Authenticate(context.Background(), good); !errors.Is(err, amsc.ErrRevocationUnchecked) {
		t.Fatalf("resolver down, FAIL_OPEN=no: %v", err)
	}
	w.dnsbl.FailWith(nil)

	// The second configured audience of cilogon is accepted.
	other := tokenissuer.Token{Subject: "sub-1", Audience: []string{"https://other.example.edu"}}
	if _, err := w.chain(t).Authenticate(context.Background(), mint(t, w.oidcIss, other)); err != nil {
		t.Fatalf("second audience: %v", err)
	}

	w.knobs["IRI_AUTH_amsc_ALGORITHMS"] = "ES256"
	if _, err := w.chain(t).Authenticate(context.Background(), good); !errors.Is(err, jwtauth.ErrAlgorithm) {
		t.Fatalf("ALGORITHMS=ES256 with an RS256 token: %v", err)
	}
}

func TestRevocationResolverKnob(t *testing.T) {
	w := newWorld(t)
	addr, stop, err := w.dnsbl.Serve("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stop() })
	w.knobs["IRI_AUTH_amsc_REVOCATION_RESOLVER"] = addr
	w.knobs["IRI_AUTH_amsc_REVOCATION_FAIL_OPEN"] = "false"
	c, err := auth.FromConfig(lookup(w.knobs))
	if err != nil {
		t.Fatal(err)
	}
	tok := tokenissuer.Keycard("auid-1", "proj-a", aud)
	tok.ID = "jti-dns"
	raw := mint(t, w.amscIss, tok)
	if _, err := c.Authenticate(context.Background(), raw); err != nil {
		t.Fatalf("before revocation: %v", err)
	}
	w.dnsbl.Revoke(w.amscIss.URL(), "jti-dns")
	if _, err := c.Authenticate(context.Background(), raw); !errors.Is(err, amsc.ErrRevoked) {
		t.Fatalf("after revocation: %v", err)
	}
}

func TestConfigErrors(t *testing.T) {
	cases := []struct {
		name  string
		edit  func(map[string]string)
		match string
	}{
		{"no providers", func(m map[string]string) { m["IRI_AUTH_PROVIDERS"] = " " }, "IRI_AUTH_PROVIDERS is empty"},
		{"duplicate", func(m map[string]string) { m["IRI_AUTH_PROVIDERS"] = "amsc AMSC" }, "listed twice"},
		{"no type", func(m map[string]string) { delete(m, "IRI_AUTH_amsc_TYPE") }, "IRI_AUTH_amsc_TYPE is required"},
		{"bad type", func(m map[string]string) { m["IRI_AUTH_amsc_TYPE"] = "saml" }, "unknown type"},
		{"no issuer", func(m map[string]string) { delete(m, "IRI_AUTH_cilogon_ISSUER") }, "IRI_AUTH_cilogon_ISSUER is required"},
		{"no audience", func(m map[string]string) { delete(m, "IRI_AUTH_amsc_AUDIENCE") }, "IRI_AUTH_amsc_AUDIENCE is required"},
		{"no project map", func(m map[string]string) { delete(m, "IRI_AUTH_amsc_PROJECT_MAP") }, "IRI_AUTH_amsc_PROJECT_MAP, IRI_AUTH_amsc_MAPPING_URL or IRI_AUTH_amsc_LINKS is required"},
		{"keycard mapping knob without URL", func(m map[string]string) { m["IRI_AUTH_amsc_MAPPING_CLAIMS"] = "email" }, "IRI_AUTH_amsc_MAPPING_CLAIMS is set but IRI_AUTH_amsc_MAPPING_URL is not"},
		{"keycard http mapping URL", func(m map[string]string) { m["IRI_AUTH_amsc_MAPPING_URL"] = "http://map.example.com/" }, "must be an https URL"},
		{"no mapfile", func(m map[string]string) { delete(m, "IRI_AUTH_cilogon_MAPFILE") }, "IRI_AUTH_cilogon_MAPFILE, IRI_AUTH_cilogon_MAPPING_URL or IRI_AUTH_cilogon_LINKS is required"},
		{"mapping knob without URL", func(m map[string]string) { m["IRI_AUTH_cilogon_MAPPING_TOKEN_FILE"] = "/etc/t" }, "IRI_AUTH_cilogon_MAPPING_TOKEN_FILE is set but IRI_AUTH_cilogon_MAPPING_URL is not"},
		{"http mapping URL", func(m map[string]string) { m["IRI_AUTH_cilogon_MAPPING_URL"] = "http://map.example.com/" }, "must be an https URL"},
		{"bad mapping timeout", func(m map[string]string) {
			m["IRI_AUTH_cilogon_MAPPING_URL"] = "https://map.example.com/"
			m["IRI_AUTH_cilogon_MAPPING_TIMEOUT"] = "soon"
		}, "IRI_AUTH_cilogon_MAPPING_TIMEOUT"},
		{"bad mapping CA file", func(m map[string]string) {
			m["IRI_AUTH_cilogon_MAPPING_URL"] = "https://map.example.com/"
			m["IRI_AUTH_cilogon_MAPPING_CA_FILE"] = "/nonexistent/ca.pem"
		}, "MAPPING_CA_FILE"},
		{"missing mapping token file", func(m map[string]string) {
			m["IRI_AUTH_cilogon_MAPPING_URL"] = "https://map.example.com/"
			m["IRI_AUTH_cilogon_MAPPING_TOKEN_FILE"] = "/nonexistent/token"
		}, "/nonexistent/token"},
		{"HS256", func(m map[string]string) { m["IRI_AUTH_cilogon_ALGORITHMS"] = "RS256,HS256" }, "HS256"},
		{"bad bool", func(m map[string]string) { m["IRI_AUTH_amsc_REVOCATION_CHECK"] = "maybe" }, "not a boolean"},
		{"bad seconds", func(m map[string]string) { m["IRI_AUTH_amsc_LEEWAY"] = "soon" }, "not a number of seconds"},
		{"bad CA file", func(m map[string]string) { m["IRI_AUTH_amsc_CA_FILE"] = "/nonexistent/ca.pem" }, "CA_FILE"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t)
			c.edit(w.knobs)
			_, err := auth.FromConfig(lookup(w.knobs))
			if err == nil || !strings.Contains(err.Error(), c.match) {
				t.Fatalf("error %v, want one containing %q", err, c.match)
			}
		})
	}
	w := newWorld(t)
	w.knobs["IRI_AUTH_PROVIDERS"] = ""
	if _, err := auth.FromConfig(lookup(w.knobs)); !errors.Is(err, auth.ErrNoProviders) {
		t.Fatalf("%v, want ErrNoProviders", err)
	}
}

// TestMappingKnobs: a provider with only MAPPING_URL maps through the
// service, trusting it through MAPPING_CA_FILE, and sends the token file's
// credential and the MAPPING_CLAIMS claims.
func TestMappingKnobs(t *testing.T) {
	w := newWorld(t)
	var calls atomic.Int64
	var gotAuthz, gotEmail string
	svc := httptest.NewTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var req struct {
			Subject string            `json:"subject"`
			Claims  map[string]string `json:"claims"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		gotAuthz, gotEmail = r.Header.Get("Authorization"), req.Claims["email"]
		rw.Header().Set("Content-Type", "application/json")
		if req.Subject == "sub-9" {
			_, _ = rw.Write([]byte(`{"user":"carol"}`))
			return
		}
		_, _ = rw.Write([]byte(`{"user":null}`))
	}))
	defer svc.Close()
	dir := t.TempDir()
	ca := filepath.Join(dir, "svc-ca.pem")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: svc.Certificate().Raw})
	if err := os.WriteFile(ca, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	tokFile := filepath.Join(dir, "mapping.token")
	if err := os.WriteFile(tokFile, []byte("site-credential\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	delete(w.knobs, "IRI_AUTH_cilogon_MAPFILE")
	w.knobs["IRI_AUTH_cilogon_MAPPING_URL"] = svc.URL + "/map"
	w.knobs["IRI_AUTH_cilogon_MAPPING_TOKEN_FILE"] = tokFile
	w.knobs["IRI_AUTH_cilogon_MAPPING_CLAIMS"] = "email"
	w.knobs["IRI_AUTH_cilogon_MAPPING_CA_FILE"] = ca
	w.knobs["IRI_AUTH_cilogon_MAPPING_CACHE_TTL"] = "0"
	tok := tokenissuer.Token{Subject: "sub-9", Audience: []string{aud}, Extra: map[string]any{"email": "carol@example.edu"}}
	raw := mint(t, w.oidcIss, tok)
	c := w.chain(t)
	for range 2 {
		p, err := c.Authenticate(context.Background(), raw)
		if err != nil || p.LocalUser != "carol" || p.Provider != "cilogon" {
			t.Fatalf("%+v %v", p, err)
		}
	}
	if calls.Load() != 2 {
		t.Fatalf("%d service requests with MAPPING_CACHE_TTL = 0, want 2", calls.Load())
	}
	if gotAuthz != "Bearer site-credential" || gotEmail != "carol@example.edu" {
		t.Fatalf("Authorization %q, email %q", gotAuthz, gotEmail)
	}
	// sub-1 was the mapfile's; without the mapfile the service does not map it.
	if _, err := c.Authenticate(context.Background(), mint(t, w.oidcIss, tokenissuer.Token{Subject: "sub-1", Audience: []string{aud}})); !errors.Is(err, oidc.ErrUnmapped) {
		t.Fatalf("unmapped: %v", err)
	}

	// Without MAPPING_CA_FILE the service's certificate is not trusted.
	delete(w.knobs, "IRI_AUTH_cilogon_MAPPING_CA_FILE")
	before := calls.Load()
	if _, err := w.chain(t).Authenticate(context.Background(), raw); !errors.Is(err, mapcallout.ErrService) {
		t.Fatalf("untrusted service: %v", err)
	}
	if calls.Load() != before {
		t.Fatal("the request reached an untrusted service")
	}
}

// TestKeycardMappingKnobs: an amsc_keycard provider with only MAPPING_URL
// maps through the service, which is always sent amsc_project_context,
// once, beside the MAPPING_CLAIMS claims.
func TestKeycardMappingKnobs(t *testing.T) {
	w := newWorld(t)
	var calls atomic.Int64
	var got map[string]any
	svc := httptest.NewTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Claims map[string]any `json:"claims"`
		}
		_ = json.Unmarshal(body, &req)
		got = req.Claims
		rw.Header().Set("Content-Type", "application/json")
		if req.Claims[amsc.ProjectClaim] == "proj-z" {
			_, _ = rw.Write([]byte(`{"user":"zoe"}`))
			return
		}
		_, _ = rw.Write([]byte(`{"user":null}`))
	}))
	defer svc.Close()
	ca := filepath.Join(t.TempDir(), "svc-ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: svc.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	delete(w.knobs, "IRI_AUTH_amsc_PROJECT_MAP")
	w.knobs["IRI_AUTH_amsc_MAPPING_URL"] = svc.URL + "/map"
	w.knobs["IRI_AUTH_amsc_MAPPING_CA_FILE"] = ca
	c := w.chain(t)
	p, err := c.Authenticate(context.Background(), mint(t, w.amscIss, tokenissuer.Keycard("auid-1", "proj-z", aud)))
	if err != nil || p.LocalUser != "zoe" || p.Provider != "amsc" || p.Project != "proj-z" {
		t.Fatalf("%+v %v", p, err)
	}
	if len(got) != 1 || got[amsc.ProjectClaim] != "proj-z" {
		t.Fatalf("claims sent %v, want only the project", got)
	}
	// proj-a was the project map's; without the map the service does not map it.
	if _, err := c.Authenticate(context.Background(), mint(t, w.amscIss, tokenissuer.Keycard("auid-1", "proj-a", aud))); !errors.Is(err, amsc.ErrUnmappedProject) {
		t.Fatalf("unmapped project: %v", err)
	}

	// MAPPING_CLAIMS adds claims; naming the project there sends it once.
	w.knobs["IRI_AUTH_amsc_MAPPING_CLAIMS"] = "email " + amsc.ProjectClaim
	tok := tokenissuer.Keycard("auid-2", "proj-z", aud)
	tok.Extra = map[string]any{"email": "zoe@example.edu"}
	if _, err := w.chain(t).Authenticate(context.Background(), mint(t, w.amscIss, tok)); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got["email"] != "zoe@example.edu" || got[amsc.ProjectClaim] != "proj-z" {
		t.Fatalf("claims sent %v", got)
	}
	if calls.Load() != 3 {
		t.Fatalf("%d service requests, want 3", calls.Load())
	}
}
