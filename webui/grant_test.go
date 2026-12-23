package webui

import (
	"context"
	"crypto/rand"
	"net/http"
	"testing"

	"github.com/PelicanPlatform/classad/collections/crypt"

	"github.com/bbockelm/htcondor-iri/grant"
	"github.com/bbockelm/htcondor-iri/store"
)

// TestSiteLoginKeepsGrant: with Grants, the login asks for the grant's
// scopes, keeps the grant (nothing revoked) and the user's IDTOKEN works
// at once; logging out keeps the grant. A login that gets no refresh
// token is refused as "grant" and its access token revoked.
func TestSiteLoginKeepsGrant(t *testing.T) {
	key := make([]byte, crypt.KeySize)
	_, _ = rand.Read(key)
	sealer, err := crypt.NewAEAD(key)
	if err != nil {
		t.Fatal(err)
	}
	grants := grant.New(grant.Options{ServiceUser: "svc"})
	st := grant.NewStore(store.NewMemory(), sealer)
	grants.SetStore(st)
	scopes := []string{"openid", "offline_access", "htcondor:idtoken", "condor:/READ", "condor:/WRITE"}
	e, api := siteEnv(t, func(o *Options) {
		o.Login.Scopes = scopes
		o.Login.Grants = grants
		grants.SetSite(grant.Site{Provider: o.Login.Site, ClientID: o.Login.ClientID, ClientSecret: o.Login.ClientSecret})
	})
	api.SetUser("alice")
	b := e.browser()
	if loc := b.siteLogin(); loc != "/files" {
		t.Fatalf("login went to %s", loc)
	}
	ctx := context.Background()
	g, ok, err := st.Get(ctx, "alice")
	if err != nil || !ok {
		t.Fatalf("no grant kept: %v", err)
	}
	if api.Whoamis() != 1 || len(api.Revoked()) != 0 || api.LiveGrants("alice") != 1 {
		t.Errorf("whoami %d, revoked %d, live grants %d", api.Whoamis(), len(api.Revoked()), api.LiveGrants("alice"))
	}
	if sc := api.Scopes(); len(sc) != 1 || sc[0] != "openid offline_access htcondor:idtoken condor:/READ condor:/WRITE" {
		t.Errorf("scopes %q", sc)
	}
	if tok, err := grants.UserToken(ctx, "alice"); err != nil || tok == "" || api.Refreshes() != 0 {
		t.Errorf("UserToken after login: %v, %d refreshes", err, api.Refreshes())
	}

	// Logging out ends the session, not the grant.
	if code := b.postStatus("/logout", b.csrfToken(), ""); code != http.StatusNoContent {
		t.Fatalf("logout: %d", code)
	}
	var after map[string]any
	if b.getJSON("/web/api/session", &after); after["user"] != nil {
		t.Fatalf("still logged in after logout: %v", after)
	}
	if g2, ok, _ := st.Get(ctx, "alice"); !ok || g2.RefreshToken != g.RefreshToken || api.LiveGrants("alice") != 1 {
		t.Error("logout dropped the grant")
	}

	// No refresh token: refused, and the access token revoked.
	e2, api2 := siteEnv(t, func(o *Options) {
		o.Login.Scopes = []string{"openid", "htcondor:idtoken"}
		o.Login.Grants = grants
	})
	api2.SetUser("bob")
	if loc := e2.browser().siteLogin(); loc != "/?login_error=grant" {
		t.Fatalf("login without a refresh token went to %s", loc)
	}
	if len(api2.Revoked()) != 1 || api2.Live() != 0 {
		t.Errorf("revoked %d, live %d", len(api2.Revoked()), api2.Live())
	}
	if _, ok, _ := st.Get(ctx, "bob"); ok {
		t.Error("a refused login kept a grant")
	}
}
