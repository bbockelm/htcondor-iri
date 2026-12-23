package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bbockelm/htcondor-iri/auth/htcapi"
	"github.com/bbockelm/htcondor-iri/auth/htcapi/htcapitest"
	"github.com/bbockelm/htcondor-iri/condor"
	"github.com/bbockelm/htcondor-iri/grant"
	"github.com/bbockelm/htcondor-iri/store"
)

// fakeIDToken is a JWT-shaped token with the given subject; nothing
// verifies its signature here.
func fakeIDToken(t *testing.T, sub string, exp time.Time) string {
	t.Helper()
	enc := func(v any) string {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return base64.RawURLEncoding.EncodeToString(b)
	}
	return enc(map[string]string{"alg": "HS256", "kid": "POOL"}) + "." +
		enc(map[string]any{"sub": sub, "iss": "ap.example.org", "exp": exp.Unix(), "iat": time.Now().Unix()}) + ".c2ln"
}

// grantConfig is a REMOTE configuration with IRI_USER_CREDENTIALS =
// htcondor-api and a token directory, which it returns.
func grantConfig(t *testing.T) (string, string) {
	t.Helper()
	tokens := filepath.Join(t.TempDir(), "tokens.d")
	if err := os.Mkdir(tokens, 0o700); err != nil {
		t.Fatal(err)
	}
	conf := remoteConfig(t, "IRI_USER_CREDENTIALS = htcondor-api\nUID_DOMAIN = example.org\n"+
		"SEC_TOKEN_DIRECTORY = "+tokens+"\nIRI_IDENTITY_STORE = memory\n"+
		"IRI_AUTH_PROVIDERS = site\nIRI_AUTH_site_TYPE = htcondor_api\nIRI_AUTH_site_ISSUER = https://ap.example.org\n"+
		"IRI_WEB_ENABLE = true\nIRI_WEB_PROVIDER = site\nIRI_WEB_CLIENT_ID = iri\n"+
		"IRI_TLS_CERTIFICATE_FILE =\nIRI_TLS_KEY_FILE =\n")
	return conf, tokens
}

// With IRI_USER_CREDENTIALS = htcondor-api, serve's credentials take the
// service token from the token directory and refuse users with no grant;
// the CLI's take the service token only; config check names the mode.
func TestRemoteGrantsSetup(t *testing.T) {
	conf, tokens := grantConfig(t)
	cfg, err := loadConfig(conf)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.GrantsFromHTCondorAPI() {
		t.Fatal("not in htcondor-api mode")
	}
	tok := fakeIDToken(t, "htcondor-iri@example.org", time.Now().Add(time.Hour))
	other := fakeIDToken(t, "condor@example.org", time.Now().Add(2*time.Hour))
	if err := os.WriteFile(filepath.Join(tokens, "iri"), []byte(other+"\n"+tok+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	creds, sealer, err := remoteGrants(ctx, cfg, log)
	if err != nil {
		t.Fatal(err)
	}
	checks := 0
	check := func(ok bool, format string, args ...any) {
		t.Helper()
		checks++
		if !ok {
			t.Errorf(format, args...)
		}
	}
	got, err := creds.ServiceToken(ctx)
	check(err == nil && got == tok, "ServiceToken: %v (the token for htcondor-iri@example.org: %v)", err, got == tok)
	_, err = creds.UserToken(ctx, "alice")
	check(errors.Is(err, grant.ErrUnavailable), "UserToken before the store is set: %v", err)

	db, err := grantDB(cfg, nil)
	check(err == nil, "grantDB with IRI_IDENTITY_STORE = memory: %v", err)
	creds.SetStore(grant.NewStore(db, sealer))
	api := htcapitest.Start(t, "iri", "secret")
	site, err := htcapi.New(htcapi.Config{Issuer: api.URL, HTTPClient: api.Client()})
	if err != nil {
		t.Fatal(err)
	}
	creds.SetSite(grant.Site{Provider: site, ClientID: "iri", ClientSecret: "secret"})
	_, err = creds.UserToken(ctx, "alice")
	check(errors.Is(err, grant.ErrNoGrant), "UserToken with no grant: %v", err)
	_, ok := db.(*store.Memory)
	check(ok, "grantDB: %T", db)

	cli, closeCLI, err := commandCredentials(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer closeCLI()
	got, err = cli.ServiceToken(ctx)
	check(err == nil && got == tok, "CLI ServiceToken: %v", err)
	_, err = cli.UserToken(ctx, "alice")
	check(errors.Is(err, condor.ErrNoUserCredentials), "CLI UserToken: %v", err)
	if _, statErr := os.Stat(filepath.Join(cfg.StateDir, "issuer.json")); statErr != nil {
		t.Errorf("serve's setup made no keystore: %v", statErr)
	}

	code, out, errs := runCmd("config", "check", "-config", conf)
	check(code == 0 && strings.Contains(out, "users:     htcondor-api"), "config check: %d %s %s", code, out, errs)

	// A token for another identity only: no service token.
	if err := os.WriteFile(filepath.Join(tokens, "iri"), []byte(other+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(tokens, later, later); err != nil {
		t.Fatal(err)
	}
	_, err = cli.ServiceToken(ctx)
	check(errors.Is(err, condor.ErrNoServiceToken), "CLI ServiceToken with no token for the server: %v", err)
	if checks != 9 {
		t.Fatalf("%d checks", checks)
	}
}
