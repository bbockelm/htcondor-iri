package condor

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/htcondor/cedar/security"
)

// signIDToken must produce exactly what cedar's GenerateJWT produces from
// the key file, for POOL (doubled before derivation) and named keys, with
// and without an issuer.
func TestSignIDTokenMatchesGenerateJWT(t *testing.T) {
	dir := t.TempDir()
	if err := security.GeneratePoolSigningKey(filepath.Join(dir, "POOL")); err != nil {
		t.Fatal(err)
	}
	if err := security.GenerateSigningKey(filepath.Join(dir, "other")); err != nil {
		t.Fatal(err)
	}
	cases := []struct{ keyID, sub, iss string }{
		{"POOL", "alice@example", "pool.example"},
		{"POOL", "htcondor-iri@example", ""},
		{"other", "bob@example", "pool.example"},
	}
	compared := 0
	for _, c := range cases {
		key, err := readSigningKey(filepath.Join(dir, c.keyID))
		if err != nil {
			t.Fatal(err)
		}
		for i := range int64(5) {
			iat, exp := 1_800_000_000+i, 1_800_001_200+i
			want, err := security.GenerateJWT(dir, c.keyID, c.sub, c.iss, iat, exp, nil)
			if err != nil {
				t.Fatal(err)
			}
			jti, _ := jwtClaims(t, want)["jti"].(string)
			got, err := signIDToken(key, c.keyID, c.sub, c.iss, iat, exp, jti)
			if err != nil {
				t.Fatal(err)
			}
			if got != want {
				t.Fatalf("%s %s: in-memory token differs from GenerateJWT's\n got %s\nwant %s", c.keyID, c.sub, got, want)
			}
			compared++
		}
	}
	if compared != 15 {
		t.Fatalf("compared %d tokens, want 15", compared)
	}
}

// After LoadKey the key file is no longer needed: a server that has given
// up root keeps minting.
func TestIDTokensMintAfterKeyFileGone(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "POOL")
	if err := security.GeneratePoolSigningKey(path); err != nil {
		t.Fatal(err)
	}
	it := &IDTokens{KeyDir: dir, Issuer: "pool.example", UIDDomain: "example", ServiceUser: "htcondor-iri"}
	if err := it.LoadKey(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	tok, err := it.UserToken(t.Context(), "alice")
	if err != nil {
		t.Fatalf("minting after the key file is gone: %v", err)
	}
	if jwtClaims(t, tok)["sub"] != "alice@example" {
		t.Fatalf("wrong subject in %v", jwtClaims(t, tok))
	}
	if err := (&IDTokens{KeyDir: dir}).LoadKey(); err == nil {
		t.Fatal("LoadKey of a missing key succeeded")
	}
}
