package testtoken_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/go-jose/go-jose/v4"
	"github.com/htcondor/cedar/security"
	cedarserver "github.com/htcondor/cedar/server"

	"github.com/bbockelm/htcondor-iri/auth"
	"github.com/bbockelm/htcondor-iri/auth/testtoken"
	"github.com/bbockelm/htcondor-iri/test/tokenissuer"
)

const aud = "https://iri.example.org"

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

// chain is an oidc provider "cilogon" whose mapfile maps sub "alice-sub"
// to alice, and an amsc_keycard provider "amsc" mapping proj-a to bob.
// Neither issuer is ever asked for keys by the tests below that use test
// tokens; both are up so the providers can be built.
func chain(t *testing.T) (*auth.Chain, *tokenissuer.Server) {
	t.Helper()
	oidcIss := tokenissuer.Start(t, tokenissuer.Options{}, true)
	amscIss := tokenissuer.Start(t, tokenissuer.Options{}, true)
	dir := t.TempDir()
	mf := filepath.Join(dir, "test.map")
	if err := os.WriteFile(mf, fmt.Appendf(nil, "SCITOKENS \"%s,alice-sub\" alice\n", oidcIss.URL()), 0o600); err != nil {
		t.Fatal(err)
	}
	projects := filepath.Join(dir, "projects.yaml")
	if err := os.WriteFile(projects, []byte("project_mapping:\n  proj-a:\n    local_user: bob\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ca := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(ca, append(oidcIss.CertPEM(), amscIss.CertPEM()...), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := auth.FromConfig(lookup(map[string]string{
		"IRI_AUTH_PROVIDERS":                 "cilogon amsc",
		"IRI_AUTH_cilogon_TYPE":              "oidc",
		"IRI_AUTH_cilogon_ISSUER":            oidcIss.URL(),
		"IRI_AUTH_cilogon_AUDIENCE":          aud,
		"IRI_AUTH_cilogon_MAPFILE":           mf,
		"IRI_AUTH_cilogon_CA_FILE":           ca,
		"IRI_AUTH_amsc_TYPE":                 "amsc_keycard",
		"IRI_AUTH_amsc_ISSUER":               amscIss.URL(),
		"IRI_AUTH_amsc_AUDIENCE":             aud,
		"IRI_AUTH_amsc_PROJECT_MAP":          projects,
		"IRI_AUTH_amsc_CA_FILE":              ca,
		"IRI_AUTH_amsc_REVOCATION_CHECK":     "false",
		"IRI_AUTH_amsc_USERINFO_CHECK":       "true",
		"IRI_AUTH_amsc_REVOCATION_FAIL_OPEN": "true",
	}))
	if err != nil {
		t.Fatal(err)
	}
	return c, oidcIss
}

// server is a cedar command server on a loopback port with the command
// registered. Peers authenticate by CLAIMTOBE; admin decides whether the
// Authorizer grants ADMINISTRATOR.
type server struct {
	addr    string
	admin   atomic.Bool
	enabled atomic.Bool
	mu      sync.Mutex
	events  []testtoken.Event
}

func (s *server) audited() []testtoken.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]testtoken.Event(nil), s.events...)
}

func startServer(t *testing.T, inst testtoken.Installer) *server {
	t.Helper()
	s := &server{}
	srv := cedarserver.New(&security.SecurityConfig{
		AuthMethods:    []security.AuthMethod{security.AuthClaimToBe},
		Authentication: security.SecurityRequired,
		Encryption:     security.SecurityRequired,
		Integrity:      security.SecurityRequired,
		CryptoMethods:  []security.CryptoMethod{security.CryptoAES},
		UIDDomain:      "pool",
		SessionCache:   security.NewSessionCache(),
	})
	current := func() testtoken.Installer { return inst }
	if err := testtoken.Register(srv, testtoken.Options{Installer: current}); !errors.Is(err, testtoken.ErrNoAuthorizer) {
		t.Fatalf("Register without an Authorizer: %v, want ErrNoAuthorizer", err)
	}
	srv.Authorizer = func(perm, _, user string) bool {
		if user == cedarserver.UnauthenticatedFQU {
			return false
		}
		return perm != "ADMINISTRATOR" || s.admin.Load()
	}
	err := testtoken.Register(srv, testtoken.Options{
		Installer: current,
		Enabled:   s.enabled.Load,
		Audit: func(e testtoken.Event) {
			s.mu.Lock()
			defer s.mu.Unlock()
			s.events = append(s.events, e)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Serve(ctx, ln)
	}()
	t.Cleanup(func() {
		cancel()
		_ = ln.Close()
		<-done
	})
	s.addr = "<" + ln.Addr().String() + ">"
	return s
}

func clientConfig() *security.SecurityConfig {
	return &security.SecurityConfig{
		AuthMethods:    []security.AuthMethod{security.AuthClaimToBe},
		Authentication: security.SecurityRequired,
		Encryption:     security.SecurityRequired,
		Integrity:      security.SecurityRequired,
		CryptoMethods:  []security.CryptoMethod{security.CryptoAES},
		UIDDomain:      "pool",
		// Each call negotiates afresh, so a refused session is not reused.
		SessionCache: security.NewSessionCache(),
	}
}

func TestInstallOverCedarEndToEnd(t *testing.T) {
	c, oidcIss := chain(t)
	s := startServer(t, c)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Not ADMINISTRATOR: the server refuses before the handler runs.
	_, err := testtoken.Call(ctx, s.addr, clientConfig(), testtoken.QueryRequest("cilogon"))
	if err == nil {
		t.Fatal("a peer without ADMINISTRATOR was answered")
	}
	t.Logf("without ADMINISTRATOR: %v", err)

	// ADMINISTRATOR, but IRI_TEST_TOKENS is false.
	s.admin.Store(true)
	_, err = testtoken.Call(ctx, s.addr, clientConfig(), testtoken.QueryRequest("cilogon"))
	var refused *testtoken.RefusedError
	if !errors.As(err, &refused) || !strings.Contains(refused.Reason, "IRI_TEST_TOKENS") {
		t.Fatalf("disabled: %v, want a refusal naming IRI_TEST_TOKENS", err)
	}

	s.enabled.Store(true)
	info, err := testtoken.Call(ctx, s.addr, clientConfig(), testtoken.QueryRequest("CILOGON"))
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if info.Provider != "cilogon" || info.Issuer != oidcIss.URL() || len(info.Audiences) != 1 || info.Audiences[0] != aud || info.ProviderType != "oidc" {
		t.Fatalf("query reply %+v", info)
	}
	alg, err := testtoken.PickAlgorithm(info.Algorithms)
	if err != nil {
		t.Fatal(err)
	}
	priv, err := testtoken.GenerateKey(alg)
	if err != nil {
		t.Fatal(err)
	}
	req, err := testtoken.InstallRequest("cilogon", "alice-sub", priv.Public(), 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := testtoken.Call(ctx, s.addr, clientConfig(), req)
	if err != nil {
		t.Fatalf("install: %v", err)
	}
	if rep.KeyID != priv.KeyID || time.Until(rep.Expires) < 4*time.Minute || time.Until(rep.Expires) > 6*time.Minute {
		t.Fatalf("install reply %+v", rep)
	}
	tok, err := testtoken.Mint(priv, testtoken.Claims{Issuer: rep.Issuer, Subject: "alice-sub", Audience: rep.Audiences, Expires: rep.Expires}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	tok0 := tok
	p, err := c.Authenticate(ctx, tok)
	if err != nil {
		t.Fatalf("the server's chain refused the test token: %v", err)
	}
	if p.LocalUser != "alice" || p.Provider != "cilogon" || p.TestKey != priv.KeyID {
		t.Fatalf("principal %+v", p)
	}

	// The same key again, a private key, an over-long lifetime and an
	// unknown provider are refused; none is installed.
	for name, req := range map[string]func() (*classad.ClassAd, error){
		"duplicate kid": func() (*classad.ClassAd, error) {
			return testtoken.InstallRequest("cilogon", "x", priv.Public(), time.Minute)
		},
		"lifetime": func() (*classad.ClassAd, error) {
			return testtoken.InstallRequest("cilogon", "x", mustKey(t).Public(), 2*time.Hour)
		},
		"provider": func() (*classad.ClassAd, error) {
			return testtoken.InstallRequest("nope", "x", mustKey(t).Public(), time.Minute)
		},
	} {
		r, err := req()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := testtoken.Call(ctx, s.addr, clientConfig(), r); !errors.As(err, &refused) {
			t.Errorf("%s: %v, want a refusal", name, err)
		}
	}

	// An amsc_keycard token from a test key skips the userinfo check
	// (which this issuer would fail) and maps the project.
	priv2 := mustKey(t)
	req, _ = testtoken.InstallRequest("amsc", "bob-sub", priv2.Public(), time.Minute)
	rep, err = testtoken.Call(ctx, s.addr, clientConfig(), req)
	if err != nil {
		t.Fatalf("install for amsc: %v", err)
	}
	tok, err = testtoken.Mint(*priv2, testtoken.Claims{Issuer: rep.Issuer, Subject: "bob-sub", Audience: rep.Audiences, Expires: rep.Expires,
		Extra: map[string]any{"amsc_project_context": "proj-a"}}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if p, err := c.Authenticate(ctx, tok); err != nil || p.LocalUser != "bob" || p.TestKey == "" {
		t.Fatalf("amsc test token: %+v %v", p, err)
	}

	// The key is bound to its subject: the same key signing for another
	// subject is refused.
	other, err := testtoken.Mint(*priv2, testtoken.Claims{Issuer: rep.Issuer, Subject: "carol-sub", Audience: rep.Audiences, Expires: rep.Expires,
		Extra: map[string]any{"amsc_project_context": "proj-a"}}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Authenticate(ctx, other); err == nil || !strings.Contains(err.Error(), "subject") {
		t.Errorf("another subject with the test key: %v, want a refusal", err)
	}

	// Removal: the cilogon key's token is refused afterwards; removing it
	// again, or a kid without the prefix, is refused.
	if rep, err := testtoken.Call(ctx, s.addr, clientConfig(), testtoken.RemoveRequest("cilogon", priv.KeyID)); err != nil || rep.KeyID != priv.KeyID {
		t.Fatalf("remove: %+v %v", rep, err)
	}
	if _, err := c.Authenticate(ctx, tok0); err == nil {
		t.Error("the removed key's token still authenticates")
	}
	for _, kid := range []string{priv.KeyID, "issuer-key"} {
		if _, err := testtoken.Call(ctx, s.addr, clientConfig(), testtoken.RemoveRequest("cilogon", kid)); !errors.As(err, &refused) {
			t.Errorf("remove %s: %v, want a refusal", kid, err)
		}
	}

	ev := s.audited()
	counts := map[string]int{}
	for _, e := range ev {
		if e.Err == "" {
			counts[e.Action]++
			if e.User == "" || e.Peer == "" || e.KeyID == "" {
				t.Errorf("event %+v", e)
			}
		} else {
			counts["refused"]++
		}
	}
	if counts[testtoken.ActionInstall] != 2 || counts[testtoken.ActionRemove] != 1 || counts["refused"] != 6 {
		t.Errorf("audit: %v, want 2 installs, 1 removal and 6 refusals: %+v", counts, ev)
	}
}

func mustKey(t *testing.T) *jose.JSONWebKey {
	t.Helper()
	k, err := testtoken.GenerateKey("ES256")
	if err != nil {
		t.Fatal(err)
	}
	return &k
}
