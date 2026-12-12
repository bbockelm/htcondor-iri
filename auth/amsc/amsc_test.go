package amsc_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bbockelm/htcondor-iri/auth/amsc"
	"github.com/bbockelm/htcondor-iri/auth/jwtauth"
	"github.com/bbockelm/htcondor-iri/auth/mapcallout"
	"github.com/bbockelm/htcondor-iri/principal"
	"github.com/bbockelm/htcondor-iri/test/tokenissuer"
)

const (
	aud     = "https://iri.example.edu"
	project = "proj-a"
	sub     = "auid-1234"
)

const mapping = `{
  "project_mapping": {
    "proj-a": {"local_user": "alice"},
    "proj-b": {"local_user": "bob", "allowed_sub": ["auid-1234", "auid-5678"]},
    "proj-c": {"local_user": "carol", "allowed_sub": []}
  }
}`

type env struct {
	iss   *tokenissuer.Server
	dnsbl *tokenissuer.DNSBL
	auth  *amsc.Authenticator
	cfg   amsc.Config
}

func writeFile(t *testing.T, name, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func setup(t *testing.T, mod func(*amsc.Config)) *env {
	t.Helper()
	e := &env{iss: tokenissuer.Start(t, tokenissuer.Options{}, true), dnsbl: tokenissuer.NewDNSBL("")}
	e.cfg = amsc.Config{
		Name:           "amsc",
		Issuer:         e.iss.URL(),
		Audiences:      []string{aud},
		ProjectMapFile: writeFile(t, "projects.json", mapping),
		RevocationZone: e.dnsbl.Zone,
		Resolver:       e.dnsbl,
		HTTPClient:     e.iss.Client(),
	}
	if mod != nil {
		mod(&e.cfg)
	}
	a, err := amsc.New(e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	e.auth = a
	return e
}

func (e *env) mint(t *testing.T, tok tokenissuer.Token) string {
	t.Helper()
	s, err := e.iss.Mint(tok)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestKeycardAccepted(t *testing.T) {
	e := setup(t, nil)
	p, err := e.auth.Authenticate(context.Background(), e.mint(t, tokenissuer.Keycard(sub, project, aud)))
	if err != nil {
		t.Fatal(err)
	}
	want := principal.Principal{LocalUser: "alice", Provider: "amsc", Issuer: e.iss.URL(), Subject: sub, Project: project}
	if p != want {
		t.Fatalf("got %+v, want %+v", p, want)
	}
}

func TestKeycardAcceptedES256(t *testing.T) {
	e := setup(t, nil)
	if _, err := e.iss.AddKey("ES256"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.auth.Authenticate(context.Background(), e.mint(t, tokenissuer.Keycard(sub, project, aud))); err != nil {
		t.Fatal(err)
	}
}

// Every case here must be refused with the named error.
func TestKeycardRefused(t *testing.T) {
	kc := func(f func(*tokenissuer.Token)) tokenissuer.Token {
		tok := tokenissuer.Keycard(sub, project, aud)
		f(&tok)
		return tok
	}
	cases := []struct {
		name string
		tok  tokenissuer.Token
		want error
	}{
		{"expired", kc(func(t *tokenissuer.Token) { t.Bad = tokenissuer.Expired }), jwtauth.ErrExpired},
		{"not yet valid", kc(func(t *tokenissuer.Token) { t.Bad = tokenissuer.NotYetValid }), jwtauth.ErrNotYetValid},
		{"issued in the future", kc(func(t *tokenissuer.Token) {
			t.Extra = map[string]any{"iat": time.Now().Add(time.Hour).Unix()}
		}), jwtauth.ErrNotYetValid},
		{"no exp", kc(func(t *tokenissuer.Token) { t.Bad = tokenissuer.NoExpiry }), jwtauth.ErrNoExpiry},
		{"wrong iss", kc(func(t *tokenissuer.Token) { t.Issuer = "https://elsewhere.example.org" }), jwtauth.ErrIssuer},
		{"iss with trailing slash", kc(func(t *tokenissuer.Token) { t.Issuer = "SELF/" }), jwtauth.ErrIssuer},
		{"aud superset of ours", kc(func(t *tokenissuer.Token) { t.Audience = []string{aud, "https://other.example.org"} }), jwtauth.ErrAudience},
		{"aud someone else's", kc(func(t *tokenissuer.Token) { t.Audience = []string{"https://other.example.org"} }), jwtauth.ErrAudience},
		{"aud prefix of ours", kc(func(t *tokenissuer.Token) { t.Audience = []string{"https://iri.example.ed"} }), jwtauth.ErrAudience},
		{"no aud", kc(func(t *tokenissuer.Token) { t.Audience = nil }), jwtauth.ErrAudience},
		{"alg none", kc(func(t *tokenissuer.Token) { t.Bad = tokenissuer.AlgNone }), jwtauth.ErrAlgorithm},
		{"HS256 keyed with the public key", kc(func(t *tokenissuer.Token) { t.Bad = tokenissuer.HS256PublicKey }), jwtauth.ErrAlgorithm},
		{"unknown kid", kc(func(t *tokenissuer.Token) { t.Bad = tokenissuer.UnknownKid }), jwtauth.ErrUnknownKey},
		{"known kid, wrong key", kc(func(t *tokenissuer.Token) { t.Bad = tokenissuer.WrongKey }), jwtauth.ErrSignature},
		{"no sub", kc(func(t *tokenissuer.Token) { t.Subject = "" }), amsc.ErrMissingClaim},
		{"no project", kc(func(t *tokenissuer.Token) { t.Project = "" }), amsc.ErrMissingClaim},
		{"project not a string", kc(func(t *tokenissuer.Token) {
			t.Extra = map[string]any{"amsc_project_context": []string{project}}
		}), amsc.ErrMissingClaim},
		{"no jti", kc(func(t *tokenissuer.Token) { t.OmitID = true }), amsc.ErrRevocationUnchecked},
		{"unmapped project", kc(func(t *tokenissuer.Token) { t.Project = "proj-z" }), amsc.ErrUnmappedProject},
		{"sub not in allowed_sub", kc(func(t *tokenissuer.Token) { t.Project = "proj-b"; t.Subject = "auid-9999" }), amsc.ErrSubNotAllowed},
		{"empty allowed_sub", kc(func(t *tokenissuer.Token) { t.Project = "proj-c" }), amsc.ErrSubNotAllowed},
	}
	e := setup(t, nil)
	ran := 0
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.tok.Issuer == "SELF/" {
				c.tok.Issuer = e.iss.URL() + "/"
			}
			p, err := e.auth.Authenticate(context.Background(), e.mint(t, c.tok))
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
		t.Fatalf("ran %d of %d cases", ran, len(cases))
	}
}

func TestTamperedSignature(t *testing.T) {
	e := setup(t, nil)
	good := e.mint(t, tokenissuer.Keycard(sub, project, aud))
	other := e.mint(t, tokenissuer.Keycard("auid-other", project, aud))
	// Header and payload of one token with the signature of another.
	forged := good[:lastDot(good)] + other[lastDot(other):]
	_, err := e.auth.Authenticate(context.Background(), forged)
	if !errors.Is(err, jwtauth.ErrSignature) {
		t.Fatalf("error %v, want ErrSignature", err)
	}
}

func lastDot(s string) int {
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == '.' {
			return i
		}
	}
	return -1
}

func TestAllowedSub(t *testing.T) {
	e := setup(t, nil)
	tok := tokenissuer.Keycard("auid-5678", "proj-b", aud)
	p, err := e.auth.Authenticate(context.Background(), e.mint(t, tok))
	if err != nil {
		t.Fatal(err)
	}
	if p.LocalUser != "bob" {
		t.Fatalf("LocalUser %q, want bob", p.LocalUser)
	}
}

func TestMultipleConfiguredAudiences(t *testing.T) {
	other := "https://iri2.example.edu"
	e := setup(t, func(c *amsc.Config) { c.Audiences = []string{aud, other} })
	tok := tokenissuer.Keycard(sub, project, aud)
	tok.Audience = []string{other, aud}
	if _, err := e.auth.Authenticate(context.Background(), e.mint(t, tok)); err != nil {
		t.Fatalf("aud within the configured set refused: %v", err)
	}
}

func TestRevokedJTI(t *testing.T) {
	e := setup(t, nil)
	tok := tokenissuer.Keycard(sub, project, aud)
	tok.ID = "jti-revoked"
	raw := e.mint(t, tok)
	if _, err := e.auth.Authenticate(context.Background(), raw); err != nil {
		t.Fatalf("before revocation: %v", err)
	}
	e.dnsbl.Revoke(e.iss.URL(), "jti-revoked")
	if _, err := e.auth.Authenticate(context.Background(), raw); !errors.Is(err, amsc.ErrRevoked) {
		t.Fatalf("after revocation: error %v, want ErrRevoked", err)
	}
	// The same jti from another issuer host is a different entry.
	tok.ID = "jti-other"
	e.dnsbl.Revoke("https://other-issuer.example.org", "jti-other")
	if _, err := e.auth.Authenticate(context.Background(), e.mint(t, tok)); err != nil {
		t.Fatalf("jti revoked only for another issuer: %v", err)
	}
}

func TestRevocationOverDNS(t *testing.T) {
	dnsbl := tokenissuer.NewDNSBL("revoked.test")
	addr, stop, err := dnsbl.Serve("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stop() })
	e := setup(t, func(c *amsc.Config) {
		c.Resolver = amsc.ResolverAt(addr)
		c.RevocationZone = "revoked.test"
		c.RevocationFailOpen = false
	})
	tok := tokenissuer.Keycard(sub, project, aud)
	tok.ID = "jti-wire"
	raw := e.mint(t, tok)
	if _, err := e.auth.Authenticate(context.Background(), raw); err != nil {
		t.Fatalf("unlisted token over DNS: %v", err)
	}
	dnsbl.Revoke(e.iss.URL(), "jti-wire")
	if _, err := e.auth.Authenticate(context.Background(), raw); !errors.Is(err, amsc.ErrRevoked) {
		t.Fatalf("listed token over DNS: error %v, want ErrRevoked", err)
	}
}

func TestRevocationLookupFailure(t *testing.T) {
	for _, failOpen := range []bool{true, false} {
		e := setup(t, func(c *amsc.Config) { c.RevocationFailOpen = failOpen })
		e.dnsbl.FailWith(tokenissuer.ErrResolverDown)
		_, err := e.auth.Authenticate(context.Background(), e.mint(t, tokenissuer.Keycard(sub, project, aud)))
		switch {
		case failOpen && err != nil:
			t.Errorf("fail-open: refused: %v", err)
		case !failOpen && !errors.Is(err, amsc.ErrRevocationUnchecked):
			t.Errorf("fail-closed: error %v, want ErrRevocationUnchecked", err)
		}
	}
}

func TestRevocationCheckDisabled(t *testing.T) {
	e := setup(t, func(c *amsc.Config) { c.DisableRevocationCheck = true })
	tok := tokenissuer.Keycard(sub, project, aud)
	tok.ID = "jti-x"
	e.dnsbl.Revoke(e.iss.URL(), "jti-x")
	if _, err := e.auth.Authenticate(context.Background(), e.mint(t, tok)); err != nil {
		t.Fatalf("check disabled: %v", err)
	}
	tok.OmitID = true
	if _, err := e.auth.Authenticate(context.Background(), e.mint(t, tok)); err != nil {
		t.Fatalf("check disabled, no jti: %v", err)
	}
}

// Names computed by the reference implementation's revocation_dns_name.
func TestRevocationNameGolden(t *testing.T) {
	zone := amsc.DefaultRevocationZone
	cases := []struct{ iss, jti, want string }{
		{"https://identity.amsc.ornl.gov/am/oauth2", "abc-123",
			"4a7850f1075d09aacddf00009f32be36.59c30740e751128de34f7f176d3eb720.revoked.americansciencecloud.org"},
		{"HTTPS://Identity.Dev.AMSC.ornl.gov:8443/am", "j",
			"29ccc70b62896afe869e7b425776d063.bcadf3e79da944f6ee56c1737af80203.revoked.americansciencecloud.org"},
		{"identity.amsc.ornl.gov", "x",
			"cc08023f5518450bbe52c2b3156b0c97.ca3783446a55e8101eef11346cfae823.revoked.americansciencecloud.org"},
	}
	for _, c := range cases {
		got, err := amsc.RevocationName(c.iss, c.jti, zone)
		if err != nil {
			t.Fatal(err)
		}
		if got != c.want {
			t.Errorf("RevocationName(%q, %q) = %s, want %s", c.iss, c.jti, got, c.want)
		}
		if ti := tokenissuer.RevocationName(c.iss, c.jti, zone); ti != c.want {
			t.Errorf("tokenissuer.RevocationName(%q, %q) = %s, want %s", c.iss, c.jti, ti, c.want)
		}
	}
	if _, err := amsc.RevocationName("https:///nohost", "j", zone); err == nil {
		t.Error("issuer without a host accepted")
	}
}

func TestUserinfoCheck(t *testing.T) {
	e := setup(t, func(c *amsc.Config) { c.UserinfoCheck = true })
	tok := tokenissuer.Keycard(sub, project, aud)
	tok.ID = "jti-live"
	if _, err := e.auth.Authenticate(context.Background(), e.mint(t, tok)); err != nil {
		t.Fatalf("live token: %v", err)
	}
	e.iss.RefuseAtUserinfo("jti-live")
	if _, err := e.auth.Authenticate(context.Background(), e.mint(t, tok)); !errors.Is(err, amsc.ErrUserinfoRefused) {
		t.Fatalf("token refused at userinfo: error %v, want ErrUserinfoRefused", err)
	}
}

func TestUserinfoUnreachableFailsClosed(t *testing.T) {
	e := setup(t, func(c *amsc.Config) {
		c.UserinfoCheck = true
		c.UserinfoURL = "https://127.0.0.1:1/userinfo"
	})
	_, err := e.auth.Authenticate(context.Background(), e.mint(t, tokenissuer.Keycard(sub, project, aud)))
	if !errors.Is(err, amsc.ErrUserinfoRefused) {
		t.Fatalf("error %v, want ErrUserinfoRefused", err)
	}
}

func TestProjectMapReloads(t *testing.T) {
	e := setup(t, nil)
	raw := e.mint(t, tokenissuer.Keycard(sub, "proj-new", aud))
	if _, err := e.auth.Authenticate(context.Background(), raw); !errors.Is(err, amsc.ErrUnmappedProject) {
		t.Fatalf("before: error %v, want ErrUnmappedProject", err)
	}
	path := e.cfg.ProjectMapFile
	if err := os.WriteFile(path, []byte(`{"project_mapping": {"proj-new": {"local_user": "dave"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(time.Minute)
	if err := os.Chtimes(path, future, future); err != nil {
		t.Fatal(err)
	}
	p, err := e.auth.Authenticate(context.Background(), raw)
	if err != nil || p.LocalUser != "dave" {
		t.Fatalf("after: %+v, %v", p, err)
	}
	// A broken replacement refuses rather than keeping the old table.
	if err := os.WriteFile(path, []byte(`{"project_mapping": {"proj-new": "dave"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	future = future.Add(time.Minute)
	if err := os.Chtimes(path, future, future); err != nil {
		t.Fatal(err)
	}
	if _, err := e.auth.Authenticate(context.Background(), raw); err == nil {
		t.Fatal("accepted with an invalid mapping file")
	}
}

func TestNewRefusesBadConfig(t *testing.T) {
	good := writeFile(t, "p.json", mapping)
	bad := writeFile(t, "bad.json", `{"project_mapping": {"p": "alice"}}`)
	cases := map[string]amsc.Config{
		"no issuer":                      {Audiences: []string{aud}, ProjectMapFile: good},
		"no audience":                    {Issuer: "https://i", ProjectMapFile: good},
		"no mapping file and no callout": {Issuer: "https://i", Audiences: []string{aud}},
		"missing file":                   {Issuer: "https://i", Audiences: []string{aud}, ProjectMapFile: good + ".nope"},
		"invalid file":                   {Issuer: "https://i", Audiences: []string{aud}, ProjectMapFile: bad},
		"HS256 allowed":                  {Issuer: "https://i", Audiences: []string{aud}, ProjectMapFile: good, Algorithms: []string{"HS256"}},
		"none allowed":                   {Issuer: "https://i", Audiences: []string{aud}, ProjectMapFile: good, Algorithms: []string{"none"}},
	}
	for name, cfg := range cases {
		if _, err := amsc.New(cfg); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// projectService is a mapping service that maps by the project claim and
// records each request's subject.
type projectService struct {
	srv   *httptest.Server
	calls atomic.Int64
	mu    sync.Mutex
	seen  []map[string]any
}

func newProjectService(t *testing.T, users map[string]string, status int) *projectService {
	t.Helper()
	s := &projectService{}
	s.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.calls.Add(1)
		if status != http.StatusOK {
			http.Error(w, "down", status)
			return
		}
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		s.seen = append(s.seen, req)
		s.mu.Unlock()
		claims, _ := req["claims"].(map[string]any)
		proj, _ := claims[amsc.ProjectClaim].(string)
		w.Header().Set("Content-Type", "application/json")
		if u, ok := users[proj]; ok {
			_ = json.NewEncoder(w).Encode(map[string]string{"user": u})
			return
		}
		_, _ = w.Write([]byte(`{"user":null}`))
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *projectService) client(t *testing.T) *mapcallout.Client {
	t.Helper()
	c, err := mapcallout.New(mapcallout.Config{
		Provider: "amsc", URL: s.srv.URL + "/map", Claims: []string{amsc.ProjectClaim}, HTTPClient: s.srv.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// TestProjectMapThenCallout: the project map answers for the projects it
// lists; the service is asked only for the others, and is never asked to
// override a project's allowed_sub.
func TestProjectMapThenCallout(t *testing.T) {
	svc := newProjectService(t, map[string]string{
		"proj-a": "mallory", // the map says alice, and wins
		"proj-c": "mallory", // the map admits nobody, and wins
		"proj-x": "xavier",
	}, http.StatusOK)
	e := setup(t, func(c *amsc.Config) { c.Callout = svc.client(t) })
	ctx := context.Background()
	cases := []struct {
		sub, project, user string
		want               error
		calls              int64 // total service requests after this case
	}{
		{sub, "proj-a", "alice", nil, 0},
		{sub, "proj-b", "bob", nil, 0},
		{"auid-9999", "proj-b", "", amsc.ErrSubNotAllowed, 0},
		{sub, "proj-c", "", amsc.ErrSubNotAllowed, 0},
		{sub, "proj-x", "xavier", nil, 1},
		{sub, "proj-unknown", "", amsc.ErrUnmappedProject, 2},
	}
	for _, c := range cases {
		p, err := e.auth.Authenticate(ctx, e.mint(t, tokenissuer.Keycard(c.sub, c.project, aud)))
		switch {
		case c.want != nil && !errors.Is(err, c.want):
			t.Fatalf("%s/%s: %+v %v, want %v", c.sub, c.project, p, err, c.want)
		case c.want == nil && (err != nil || p.LocalUser != c.user || p.Project != c.project):
			t.Fatalf("%s/%s: %+v %v, want %s", c.sub, c.project, p, err, c.user)
		}
		if n := svc.calls.Load(); n != c.calls {
			t.Fatalf("%s/%s: %d service requests, want %d", c.sub, c.project, n, c.calls)
		}
	}
	svc.mu.Lock()
	defer svc.mu.Unlock()
	req := svc.seen[0]
	if req["provider"] != "amsc" || req["issuer"] != e.iss.URL() || req["subject"] != sub {
		t.Fatalf("request %v", req)
	}
}

func TestCalloutOnlyKeycard(t *testing.T) {
	svc := newProjectService(t, map[string]string{"proj-x": "xavier"}, http.StatusOK)
	e := setup(t, func(c *amsc.Config) { c.ProjectMapFile, c.Callout = "", svc.client(t) })
	p, err := e.auth.Authenticate(context.Background(), e.mint(t, tokenissuer.Keycard(sub, "proj-x", aud)))
	want := principal.Principal{LocalUser: "xavier", Provider: "amsc", Issuer: e.iss.URL(), Subject: sub, Project: "proj-x"}
	if err != nil || p != want {
		t.Fatalf("got %+v %v, want %+v", p, err, want)
	}
	// Checks before the mapping still apply, and stop the request.
	tok := tokenissuer.Keycard(sub, "proj-x", aud)
	tok.ID = "jti-revoked"
	e.dnsbl.Revoke(e.iss.URL(), "jti-revoked")
	before := svc.calls.Load()
	if _, err := e.auth.Authenticate(context.Background(), e.mint(t, tok)); !errors.Is(err, amsc.ErrRevoked) {
		t.Fatalf("revoked: %v", err)
	}
	if _, err := e.auth.Authenticate(context.Background(), e.mint(t, tokenissuer.Keycard(sub, "", aud))); !errors.Is(err, amsc.ErrMissingClaim) {
		t.Fatalf("no project: %v", err)
	}
	if svc.calls.Load() != before {
		t.Fatal("a refused token reached the mapping service")
	}
}

func TestCalloutFailureRefusesKeycard(t *testing.T) {
	svc := newProjectService(t, nil, http.StatusInternalServerError)
	e := setup(t, func(c *amsc.Config) { c.Callout = svc.client(t) })
	if p, err := e.auth.Authenticate(context.Background(), e.mint(t, tokenissuer.Keycard(sub, "proj-a", aud))); err != nil || p.LocalUser != "alice" {
		t.Fatalf("mapped project with the service down: %+v %v", p, err)
	}
	if _, err := e.auth.Authenticate(context.Background(), e.mint(t, tokenissuer.Keycard(sub, "proj-x", aud))); !errors.Is(err, mapcallout.ErrService) {
		t.Fatalf("service down: %v, want ErrService", err)
	}
}
