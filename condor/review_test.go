package condor

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/htcondor/cedar/security"
)

// TestReview_IDTokensRefusesPrivilegedUsers: the co-located credential
// must refuse the same local names the off-host issuer refuses
// (issuer.CheckUser): root, condor, the server's own account, and anything
// that is not a plain account name (an "@" would let the mapped name pick
// the domain of the IDTOKEN subject). Expected: an error for each; today
// every one is minted.
func TestReview_IDTokensRefusesPrivilegedUsers(t *testing.T) {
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
