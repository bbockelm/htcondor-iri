package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bbockelm/htcondor-iri/auth"
	"github.com/bbockelm/htcondor-iri/auth/amsc"
	"github.com/bbockelm/htcondor-iri/auth/jwtauth"
)

// TestBinary runs the built binary the way integration tests and the
// client harness will: serve over HTTPS with a DNSBL, mint with the CLI,
// and authenticate the tokens with authenticators built from knobs.
func TestBinary(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs the binary")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "iri-test-issuer")
	build := exec.Command("go", "build", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	keys := filepath.Join(dir, "keys.json")
	ca := filepath.Join(dir, "ca.pem")

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	srv := exec.CommandContext(ctx, bin, "serve", "-listen", "127.0.0.1:0", "-keys", keys,
		"-tls-self-signed", "-tls-ca-out", ca, "-dns-listen", "127.0.0.1:0", "-zone", "revoked.test",
		"-revoke", "jti-pre")
	stdout, err := srv.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	srv.Stderr = os.Stderr
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = srv.Process.Signal(os.Interrupt)
		_ = srv.Wait()
	})
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatalf("reading the ready line: %v", err)
	}
	var ready struct{ Issuer, DNS, Zone string }
	if err := json.Unmarshal([]byte(line), &ready); err != nil {
		t.Fatalf("ready line %q: %v", line, err)
	}

	projects := filepath.Join(dir, "projects.json")
	if err := os.WriteFile(projects, []byte(`{"project_mapping": {"interactive": {"local_user": "alice"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	knobs := map[string]string{
		"IRI_AUTH_PROVIDERS":                 "amsc",
		"IRI_AUTH_amsc_TYPE":                 "amsc_keycard",
		"IRI_AUTH_amsc_ISSUER":               ready.Issuer,
		"IRI_AUTH_amsc_AUDIENCE":             "https://iri.test",
		"IRI_AUTH_amsc_PROJECT_MAP":          projects,
		"IRI_AUTH_amsc_CA_FILE":              ca,
		"IRI_AUTH_amsc_REVOCATION_ZONE":      ready.Zone,
		"IRI_AUTH_amsc_REVOCATION_RESOLVER":  ready.DNS,
		"IRI_AUTH_amsc_REVOCATION_FAIL_OPEN": "false",
		"IRI_AUTH_amsc_USERINFO_CHECK":       "true",
	}
	chain, err := auth.FromConfig(func(n string) (string, bool) { v, ok := knobs[n]; return v, ok })
	if err != nil {
		t.Fatal(err)
	}

	mintCLI := func(extra ...string) string {
		t.Helper()
		args := append([]string{"mint", "-keys", keys, "-iss", ready.Issuer, "-aud", "https://iri.test",
			"-sub", "auid-1", "-project", "interactive"}, extra...)
		out, err := exec.Command(bin, args...).Output()
		if err != nil {
			t.Fatalf("mint %v: %v", extra, err)
		}
		return strings.TrimSpace(string(out))
	}

	p, err := chain.Authenticate(ctx, mintCLI())
	if err != nil {
		t.Fatalf("good token: %v", err)
	}
	if p.LocalUser != "alice" || p.Provider != "amsc" {
		t.Fatalf("principal %+v", p)
	}
	if _, err := chain.Authenticate(ctx, mintCLI("-jti", "jti-pre")); !errors.Is(err, amsc.ErrRevoked) {
		t.Fatalf("token revoked at startup: %v", err)
	}
	if _, err := chain.Authenticate(ctx, mintCLI("-bad", "expired")); !errors.Is(err, jwtauth.ErrExpired) {
		t.Fatalf("-bad expired: %v", err)
	}
	if _, err := chain.Authenticate(ctx, mintCLI("-bad", "hs256-pubkey")); !errors.Is(err, jwtauth.ErrAlgorithm) {
		t.Fatalf("-bad hs256-pubkey: %v", err)
	}

	// Revoke over HTTP, then the same token is refused.
	tok := mintCLI("-jti", "jti-late")
	if _, err := chain.Authenticate(ctx, tok); err != nil {
		t.Fatalf("before /test/revoke: %v", err)
	}
	client, err := jwtauth.HTTPClient(ca, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.PostForm(ready.Issuer+"/test/revoke", url.Values{"jti": {"jti-late"}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/test/revoke: status %d", resp.StatusCode)
	}
	if _, err := chain.Authenticate(ctx, tok); !errors.Is(err, amsc.ErrRevoked) {
		t.Fatalf("after /test/revoke: %v", err)
	}

	// Mint over HTTP.
	resp, err = client.Post(ready.Issuer+"/test/mint", "application/json",
		strings.NewReader(`{"sub":"auid-2","aud":["https://iri.test"],"amsc_project_context":"interactive"}`))
	if err != nil {
		t.Fatal(err)
	}
	body := new(strings.Builder)
	_, _ = bufio.NewReader(resp.Body).WriteTo(body)
	resp.Body.Close()
	if p, err := chain.Authenticate(ctx, strings.TrimSpace(body.String())); err != nil || p.Subject != "auid-2" {
		t.Fatalf("/test/mint token: %+v, %v", p, err)
	}
}
