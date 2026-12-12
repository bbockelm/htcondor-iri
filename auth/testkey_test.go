package auth_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/bbockelm/htcondor-iri/auth"
	"github.com/bbockelm/htcondor-iri/auth/testtoken"
	"github.com/bbockelm/htcondor-iri/test/tokenissuer"
)

// TestTestKeyNeverPrivileged: with a mapfile that maps any subject to the
// account of the same name, a token signed by a temporary key is refused
// for root, condor, IRI_SERVICE_USER, every QUEUE_SUPER_USERS entry and
// every IRI_ADMINS account,
// and accepted for an ordinary account. The issuer's own tokens are not
// affected.
func TestTestKeyNeverPrivileged(t *testing.T) {
	iss := tokenissuer.Start(t, tokenissuer.Options{}, true)
	dir := t.TempDir()
	mf := filepath.Join(dir, "capture.map")
	// SCITOKENS /^https:\/\/<issuer>,(.*)$/ \1
	re := strings.ReplaceAll("^"+regexp.QuoteMeta(iss.URL())+",(.*)$", "/", `\/`)
	if err := os.WriteFile(mf, []byte("SCITOKENS /"+re+"/ \\1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ca := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(ca, iss.CertPEM(), 0o600); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	chain, err := auth.FromConfig(lookup(map[string]string{
		"IRI_AUTH_PROVIDERS":                   "idp",
		"IRI_AUTH_idp_TYPE":                    "oidc",
		"IRI_AUTH_idp_ISSUER":                  iss.URL(),
		"IRI_AUTH_idp_AUDIENCE":                aud,
		"IRI_AUTH_idp_MAPFILE":                 mf,
		"IRI_AUTH_idp_CA_FILE":                 ca,
		"IRI_SERVICE_USER":                     "iri",
		"QUEUE_SUPER_USERS":                    "root, condor, schedadmin@example.net",
		"IRI_ADMINS":                           "ops",
		"CERTIFICATE_MAPFILE_ASSUME_HASH_KEYS": "true",
	}), auth.WithLogger(slog.New(slog.NewTextHandler(&logs, nil))))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(chain.PrivilegedAccounts(), " "); got != "condor iri ops root schedadmin" {
		t.Errorf("PrivilegedAccounts = %q", got)
	}
	ctx := context.Background()
	mint := func(sub string) string {
		t.Helper()
		priv, err := testtoken.GenerateKey("ES256")
		if err != nil {
			t.Fatal(err)
		}
		exp := time.Now().Add(5 * time.Minute)
		if _, err := chain.InstallTemporaryKey(ctx, "idp", priv.Public(), exp, sub, "test"); err != nil {
			t.Fatal(err)
		}
		tok, err := testtoken.Mint(priv, testtoken.Claims{Issuer: iss.URL(), Subject: sub, Audience: []string{aud}, Expires: exp}, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}

	if p, err := chain.Authenticate(ctx, mint("alice")); err != nil || p.LocalUser != "alice" || p.TestKey == "" {
		t.Fatalf("an ordinary account: %+v %v", p, err)
	}
	for _, sub := range []string{"root", "condor", "iri", "schedadmin", "ops"} {
		if _, err := chain.Authenticate(ctx, mint(sub)); !errors.Is(err, auth.ErrTestKeyPrivileged) {
			t.Errorf("test token for %s: %v, want ErrTestKeyPrivileged", sub, err)
		}
	}
	if n := strings.Count(logs.String(), "test token refused: it maps to a privileged account"); n != 5 {
		t.Errorf("%d refusals logged, want 5:\n%s", n, logs.String())
	}

	// The issuer's own token for root is the mapfile's business, as before.
	tok, err := iss.Mint(tokenissuer.Token{Subject: "root", Audience: []string{aud}})
	if err != nil {
		t.Fatal(err)
	}
	if p, err := chain.Authenticate(ctx, tok); err != nil || p.LocalUser != "root" || p.TestKey != "" {
		t.Errorf("the issuer's token: %+v %v", p, err)
	}
}

// TestPrivilegedFormerAdminsKnob: IRI_WEB_ADMINS counts when IRI_ADMINS is
// not set.
func TestPrivilegedFormerAdminsKnob(t *testing.T) {
	for _, c := range []struct {
		kv   map[string]string
		want string
	}{
		{map[string]string{"IRI_WEB_ADMINS": "webops"}, "condor htcondor-iri root webops"},
		{map[string]string{"IRI_WEB_ADMINS": "webops", "IRI_ADMINS": "ops"}, "condor htcondor-iri ops root"},
	} {
		kv := map[string]string{"IRI_AUTH_PROVIDERS": "idp", "IRI_AUTH_idp_TYPE": "oidc", "IRI_AUTH_idp_ISSUER": "https://idp.example.com",
			"IRI_AUTH_idp_AUDIENCE": aud, "IRI_AUTH_idp_MAPFILE": "/dev/null", "IRI_AUTH_idp_JWKS_URL": "https://idp.example.com/jwks"}
		for k, v := range c.kv {
			kv[k] = v
		}
		chain, err := auth.FromConfig(lookup(kv))
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(chain.PrivilegedAccounts(), " "); got != c.want {
			t.Errorf("%v: PrivilegedAccounts = %q, want %q", c.kv, got, c.want)
		}
	}
}
