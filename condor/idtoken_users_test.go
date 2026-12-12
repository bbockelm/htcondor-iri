package condor

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/htcondor/cedar/security"
)

// TestIDTokensRefusesPrivilegedUsers: the co-located credential
// refuses the same local names the off-host issuer refuses
// (issuer.CheckUser): root, condor, the server's own account, and anything
// that is not a plain account name, such as a name containing "@", "/" or
// a space. UserToken returns an error for each.
func TestIDTokensRefusesPrivilegedUsers(t *testing.T) {
	dir := t.TempDir()
	if err := security.GeneratePoolSigningKey(filepath.Join(dir, "POOL")); err != nil {
		t.Fatal(err)
	}
	it := &IDTokens{KeyDir: dir, Issuer: "pool.example", UIDDomain: "example", ServiceUser: "htcondor-iri"}
	for _, user := range []string{"root", "condor", "htcondor-iri", "alice@other.example", "alice bob", "../x"} {
		tok, err := it.UserToken(context.Background(), user)
		if err == nil {
			t.Errorf("UserToken(%q) minted a token with sub %v; want a refusal", user, jwtClaims(t, tok)["sub"])
		}
	}
}
