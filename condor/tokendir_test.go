package condor

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// fakeJWT is a JWT-shaped token with the claims; its signature is not
// one (TokenDir reads claims only).
func fakeJWT(t *testing.T, claims map[string]any) string {
	t.Helper()
	h, _ := json.Marshal(map[string]string{"alg": "HS256", "kid": "POOL"})
	p, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(h) + "." + base64.RawURLEncoding.EncodeToString(p) + ".c2ln"
}

// TestTokenDir: the token naming the subject is picked among the
// directory's; a token replaced in place is read after the recheck
// interval, a new file at once (the directory's mtime changes); an expired
// or missing token is refused.
func TestTokenDir(t *testing.T) {
	dir := t.TempDir()
	now := time.Unix(1_800_000_000, 0)
	clock := func() time.Time { return now }
	sub := "htcondor-iri@example.org"
	write := func(name string, lines ...string) {
		t.Helper()
		var b []byte
		for _, l := range lines {
			b = append(b, l+"\n"...)
		}
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	other := fakeJWT(t, map[string]any{"sub": "condor@example.org", "exp": now.Unix() + 3600})
	first := fakeJWT(t, map[string]any{"sub": sub, "iss": "ap.example.org", "exp": now.Unix() + 3600, "jti": "1"})
	write("pool", "# a comment", "", other)
	write("iri", first)
	if err := os.Mkdir(filepath.Join(dir, "..data"), 0o700); err != nil {
		t.Fatal(err)
	}
	d := &TokenDir{Dir: dir, Subject: sub, Issuer: "ap.example.org", ReadDir: os.ReadDir, ReadFile: os.ReadFile, Now: clock}
	ctx := context.Background()
	checks := 0
	got := func(want string, what string) {
		t.Helper()
		checks++
		tok, err := d.Token(ctx)
		if err != nil || tok != want {
			t.Fatalf("%s: got a different token (err %v)", what, err)
		}
	}
	got(first, "first read")

	// Replaced in place: the directory's mtime may not change, so the
	// old token stands until the recheck interval passes.
	second := fakeJWT(t, map[string]any{"sub": sub, "iss": "ap.example.org", "exp": now.Unix() + 7200, "jti": "2"})
	st, _ := os.Stat(dir)
	write("iri", second)
	_ = os.Chtimes(dir, st.ModTime(), st.ModTime())
	got(first, "before the recheck")
	now = now.Add(DefaultRecheckInterval)
	got(second, "after the recheck")

	// A new file changes the directory's mtime: read at once. Among
	// several of the subject's tokens, the issuer's is preferred over a
	// later-expiring one from another issuer.
	foreign := fakeJWT(t, map[string]any{"sub": sub, "iss": "elsewhere", "exp": now.Unix() + 99999})
	write("zz-foreign", foreign)
	_ = os.Chtimes(dir, now.Add(time.Second), now.Add(time.Second))
	got(second, "issuer preferred")
	third := fakeJWT(t, map[string]any{"sub": sub, "iss": "ap.example.org", "exp": now.Unix() + 9999, "jti": "3"})
	write("iri2", third)
	_ = os.Chtimes(dir, now.Add(2*time.Second), now.Add(2*time.Second))
	got(third, "latest to expire")

	// Expired tokens are not offered.
	now = now.Add(48 * time.Hour)
	checks++
	if _, err := d.Token(ctx); !errors.Is(err, ErrNoServiceToken) {
		t.Fatalf("expired tokens: %v", err)
	}
	for _, f := range []string{"iri", "iri2", "zz-foreign"} {
		_ = os.Remove(filepath.Join(dir, f))
	}
	checks++
	if _, err := d.Token(ctx); !errors.Is(err, ErrNoServiceToken) {
		t.Fatalf("no token: %v", err)
	}
	if checks != 7 {
		t.Fatalf("%d checks", checks)
	}
}

// TestServiceTokenOnly acts as no user.
func TestServiceTokenOnly(t *testing.T) {
	dir := t.TempDir()
	tok := fakeJWT(t, map[string]any{"sub": "htcondor-iri@example.org"})
	if err := os.WriteFile(filepath.Join(dir, "t"), []byte(tok), 0o600); err != nil {
		t.Fatal(err)
	}
	c := ServiceTokenOnly{Source: &TokenDir{Dir: dir, Subject: "htcondor-iri@example.org", ReadDir: os.ReadDir, ReadFile: os.ReadFile}}
	if _, err := c.UserToken(context.Background(), "alice"); !errors.Is(err, ErrNoUserCredentials) {
		t.Errorf("UserToken: %v", err)
	}
	if got, err := c.ServiceToken(context.Background()); err != nil || got != tok {
		t.Errorf("ServiceToken: err %v", err)
	}
	if m := c.AuthMethods(); len(m) != 1 {
		t.Errorf("AuthMethods %v", m)
	}
}
