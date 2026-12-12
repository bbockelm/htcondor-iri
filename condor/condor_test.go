package condor

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/htcondor/cedar/security"
)

func TestTokenOnlyDropsProcessIdentity(t *testing.T) {
	in := []security.AuthMethod{security.AuthFS, security.AuthIDTokens, security.AuthClaimToBe,
		security.AuthSciTokens, security.AuthNone, security.AuthSSL}
	got := TokenOnly(in)
	want := []security.AuthMethod{security.AuthIDTokens, security.AuthSciTokens, security.AuthSSL}
	if !slices.Equal(got, want) {
		t.Fatalf("TokenOnly = %v, want %v", got, want)
	}
}

func jwtClaims(t *testing.T, tok string) map[string]any {
	t.Helper()
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("not a JWT: %q", tok)
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestIDTokensMintAndCache(t *testing.T) {
	dir := t.TempDir()
	if err := security.GeneratePoolSigningKey(filepath.Join(dir, "POOL")); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_800_000_000, 0)
	it := &IDTokens{KeyDir: dir, Issuer: "pool.example", UIDDomain: "example", ServiceUser: "htcondor-iri",
		Lifetime: 10 * time.Minute, Now: func() time.Time { return now }}
	ctx := context.Background()

	a1, err := it.UserToken(ctx, "alice")
	if err != nil {
		t.Fatal(err)
	}
	c := jwtClaims(t, a1)
	if c["sub"] != "alice@example" || c["iss"] != "pool.example" {
		t.Fatalf("claims = %v", c)
	}
	if exp, _ := c["exp"].(float64); int64(exp) != now.Add(10*time.Minute).Unix() {
		t.Fatalf("exp = %v", c["exp"])
	}

	b, err := it.UserToken(ctx, "bob")
	if err != nil {
		t.Fatal(err)
	}
	if jwtClaims(t, b)["sub"] != "bob@example" {
		t.Fatal("bob's token names someone else")
	}

	now = now.Add(7 * time.Minute) // 3 minutes left: more than a fifth
	if a2, _ := it.UserToken(ctx, "alice"); a2 != a1 {
		t.Fatal("token not reused while fresh")
	}
	now = now.Add(2 * time.Minute) // 1 minute left: less than a fifth
	a3, _ := it.UserToken(ctx, "alice")
	if a3 == a1 {
		t.Fatal("token reused past its refresh point")
	}

	s, err := it.ServiceToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if jwtClaims(t, s)["sub"] != "htcondor-iri@example" {
		t.Fatal("service token subject")
	}
}

func TestIDTokensOfferOnlyTOKEN(t *testing.T) {
	var creds Credentials = &IDTokens{}
	m, ok := creds.(MethodLimiter)
	if !ok {
		t.Fatal("IDTokens does not limit the methods it is offered with")
	}
	if got := m.AuthMethods(); !slices.Equal(got, []security.AuthMethod{security.AuthToken}) {
		t.Fatalf("AuthMethods = %v, want [TOKEN]", got)
	}
}
