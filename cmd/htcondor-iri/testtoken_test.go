package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/htcondor/cedar/security"
	cedarserver "github.com/htcondor/cedar/server"

	"github.com/bbockelm/htcondor-iri/auth"
	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/test/tokenissuer"
)

// syncBuffer is a log sink the server goroutine and the test share.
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

// startCommandServer serves the test-token command for cfg and chain on a
// loopback port, granting every authenticated (FS) peer every
// permission, and returns its address.
func startCommandServer(t *testing.T, cfg *config.Config, chain *auth.Chain, log *slog.Logger) string {
	t.Helper()
	srv := cedarserver.New(&security.SecurityConfig{
		AuthMethods:    []security.AuthMethod{security.AuthFS},
		Authentication: security.SecurityRequired,
		Encryption:     security.SecurityRequired,
		Integrity:      security.SecurityRequired,
		CryptoMethods:  []security.CryptoMethod{security.CryptoAES},
		UIDDomain:      "pool",
		SessionCache:   security.NewSessionCache(),
	})
	srv.Authorizer = func(_, _, user string) bool { return user != cedarserver.UnauthenticatedFQU }
	if err := registerTestTokenCommand(srv, cfg, chain, log); err != nil {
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
	return "<" + ln.Addr().String() + ">"
}

func TestTestTokenCommand(t *testing.T) {
	iss := tokenissuer.Start(t, tokenissuer.Options{}, true)
	dir := t.TempDir()
	mf := filepath.Join(dir, "test.map")
	if err := os.WriteFile(mf, fmt.Appendf(nil, "SCITOKENS \"%s,alice-sub\" alice\n", iss.URL()), 0o600); err != nil {
		t.Fatal(err)
	}
	ca := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(ca, iss.CertPEM(), 0o600); err != nil {
		t.Fatal(err)
	}
	file := writeConfig(t,
		"IRI_AUTH_PROVIDERS = cilogon",
		"IRI_AUTH_cilogon_TYPE = oidc",
		"IRI_AUTH_cilogon_ISSUER = "+iss.URL(),
		"IRI_AUTH_cilogon_AUDIENCE = https://iri.example.org",
		"IRI_AUTH_cilogon_MAPFILE = "+mf,
		"IRI_AUTH_cilogon_CA_FILE = "+ca,
		"IRI_TEST_TOKENS = true",
		"SEC_CLIENT_AUTHENTICATION_METHODS = FS",
		"SEC_CLIENT_CRYPTO_METHODS = AES",
	)
	cfg, err := loadConfig(file)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.TestTokens {
		t.Fatal("IRI_TEST_TOKENS = true did not load")
	}
	chain, err := auth.FromConfig(cfg.Param)
	if err != nil {
		t.Fatal(err)
	}
	logs := &syncBuffer{}
	addr := startCommandServer(t, cfg, chain, slog.New(slog.NewTextHandler(logs, nil)))

	var stdout, stderr bytes.Buffer
	code := runTestToken([]string{"-config", file, "-provider", "cilogon", "-sub", "alice-sub", "-claim", "groups=x", "-lifetime", "5m", "-address", addr}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("test-token exit %d: %s", code, stderr.String())
	}
	tok := strings.TrimSpace(stdout.String())
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	p, err := chain.Authenticate(ctx, tok)
	if err != nil || p.LocalUser != "alice" || !strings.HasPrefix(p.TestKey, "iri-test-") {
		t.Fatalf("the minted token authenticates as %+v, %v", p, err)
	}
	if !strings.Contains(stderr.String(), "installed for provider cilogon") {
		t.Errorf("stderr: %s", stderr.String())
	}
	claims := jwtClaims(t, tok)
	if claims["groups"] != "x" || claims["sub"] != "alice-sub" || claims["aud"] != "https://iri.example.org" {
		t.Errorf("claims: %v", claims)
	}
	if _, ok := claims["exp"].(float64); !ok {
		t.Errorf("no exp: %v", claims)
	}
	// Installations and refusals are audited; queries are not.
	if n := strings.Count(logs.String(), "audit: test-token key installation"); n != 1 {
		t.Errorf("want 1 audit record, got %d:\n%s", n, logs.String())
	}

	// The same server with IRI_TEST_TOKENS false refuses, naming the knob.
	off := *cfg
	off.TestTokens = false
	addrOff := startCommandServer(t, &off, chain, slog.New(slog.NewTextHandler(logs, nil)))
	stdout.Reset()
	stderr.Reset()
	if code := runTestToken([]string{"-config", file, "-provider", "cilogon", "-sub", "alice-sub", "-address", addrOff}, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "IRI_TEST_TOKENS") || stdout.Len() != 0 {
		t.Errorf("disabled: exit %d, stdout %q, stderr %s", code, stdout.String(), stderr.String())
	}
	if n := strings.Count(logs.String(), "audit: test-token key installation"); n != 2 {
		t.Errorf("the refusal was not audited: %d records", n)
	}

	// No chain (no provider configured): refused.
	addrNone := startCommandServer(t, cfg, nil, slog.New(slog.NewTextHandler(logs, nil)))
	stderr.Reset()
	if code := runTestToken([]string{"-config", file, "-provider", "cilogon", "-sub", "alice-sub", "-address", addrNone}, &stdout, &stderr); code != 1 {
		t.Errorf("no chain: exit %d, %s", code, stderr.String())
	}
}

func TestTestTokenArguments(t *testing.T) {
	file := writeConfig(t,
		"IRI_AUTH_PROVIDERS = amsc",
		"IRI_AUTH_amsc_TYPE = amsc_keycard",
		"IRI_AUTH_amsc_ISSUER = https://iri.example.org/issuer",
		"IRI_AUTH_amsc_AUDIENCE = https://iri.example.org",
		"IRI_AUTH_amsc_PROJECT_MAP = /nonexistent",
	)
	cases := []struct {
		args []string
		code int
		msg  string
	}{
		{[]string{"-provider", "amsc"}, 2, "usage:"},
		{[]string{"-provider", "amsc", "-sub", "u", "-lifetime", "2h"}, 2, "-lifetime must be between"},
		{[]string{"-provider", "amsc", "-sub", "u", "-claim", "iss=x"}, 2, `claim "iss" is set by the tool`},
		{[]string{"-provider", "amsc", "-sub", "u", "-config", file}, 1, "pass -claim amsc_project_context=<project>"},
		{[]string{"-provider", "other", "-sub", "u", "-config", file}, 1, `no provider "other"`},
		{[]string{"-provider", "amsc", "-sub", "u", "-claim", "amsc_project_context=p", "-config", file}, 1, "IRI_ADDRESS_FILE"},
	}
	for _, c := range cases {
		var stdout, stderr bytes.Buffer
		if code := runTestToken(c.args, &stdout, &stderr); code != c.code || !strings.Contains(stderr.String(), c.msg) {
			t.Errorf("%q: exit %d, stderr %s; want %d and %q", c.args, code, stderr.String(), c.code, c.msg)
		}
	}

	addrFile := filepath.Join(t.TempDir(), "address")
	if err := os.WriteFile(addrFile, []byte("<127.0.0.1:1>\nsecond line\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(writeConfig(t, "IRI_ADDRESS_FILE = "+addrFile))
	if err != nil {
		t.Fatal(err)
	}
	if a, err := serverAddress(cfg, ""); err != nil || a != "<127.0.0.1:1>" {
		t.Errorf("serverAddress = %q, %v", a, err)
	}
	if a, _ := serverAddress(cfg, "<10.0.0.1:2>"); a != "<10.0.0.1:2>" {
		t.Errorf("-address does not win: %q", a)
	}
}

func TestSelfTestCLI(t *testing.T) {
	// No signing key, so no schedd connection: the report fails and says
	// why, and -json is one document.
	file := writeConfig(t, "SEC_PASSWORD_DIRECTORY =", "COLLECTOR_HOST = localhost:9618", "IRI_FROBNICATE = 1")
	var stdout, stderr bytes.Buffer
	if code := runSelfTest([]string{"-config", file, "-json"}, &stdout, &stderr); code != 1 {
		t.Fatalf("exit %d, want 1; stderr %s", code, stderr.String())
	}
	var doc struct {
		Results []struct{ Group, Check, Status, Reason, Fix string }
		Summary map[string]int
	}
	if err := json.Unmarshal(stdout.Bytes(), &doc); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, stdout.String())
	}
	got := map[string]string{}
	for _, r := range doc.Results {
		got[r.Group+"/"+r.Check] = r.Status
	}
	for k, v := range map[string]string{"config/load": "PASS", "config/unknown-knob": "WARN", "schedd/reachable": "FAIL", "filesystem/home": "PASS"} {
		if got[k] != v {
			t.Errorf("%s = %q, want %s (%v)", k, got[k], v, got)
		}
	}
	if doc.Summary["fail"] == 0 || doc.Summary["total"] != len(doc.Results) {
		t.Errorf("summary %v", doc.Summary)
	}

	// A configuration that does not load fails with exit 1, as text.
	stdout.Reset()
	bad := writeConfig(t, "IRI_BACKEND = XX")
	if code := runSelfTest([]string{"-config", bad}, &stdout, &stderr); code != 1 || !strings.Contains(stdout.String(), "FAIL  config") || !strings.Contains(stdout.String(), "IRI_BACKEND") {
		t.Errorf("exit %d:\n%s", code, stdout.String())
	}

	// -e2e without a way to get a token fails that step only.
	stdout.Reset()
	if code := runSelfTest([]string{"-config", file, "-e2e"}, &stdout, &stderr); code != 1 || !strings.Contains(stdout.String(), "e2e         token") {
		t.Errorf("e2e without a token: exit %d:\n%s", code, stdout.String())
	}

	if code := runSelfTest([]string{"extra"}, &stdout, &stderr); code != 2 {
		t.Errorf("stray argument: exit %d", code)
	}
}
