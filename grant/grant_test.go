package grant_test

import (
	"context"
	"crypto/rand"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/collections/crypt"

	"github.com/bbockelm/htcondor-iri/auth/htcapi"
	"github.com/bbockelm/htcondor-iri/auth/htcapi/htcapitest"
	"github.com/bbockelm/htcondor-iri/grant"
	"github.com/bbockelm/htcondor-iri/identity"
	"github.com/bbockelm/htcondor-iri/principal"
	"github.com/bbockelm/htcondor-iri/store"
)

// loginScopes are the scopes the login asks for in this mode.
var loginScopes = []string{"openid", "offline_access", "htcondor:idtoken", "condor:/READ", "condor:/WRITE"}

// flakyDB is a Memory whose writes fail while failWrites is set.
type flakyDB struct {
	*store.Memory
	failWrites atomic.Bool
}

func (f *flakyDB) ReplaceIf(ctx context.Context, table, key string, match func(string, bool) bool, text string) (bool, error) {
	if f.failWrites.Load() {
		return false, errors.New("htcondordb is down")
	}
	return f.Memory.ReplaceIf(ctx, table, key, match, text)
}

type fixture struct {
	api   *htcapitest.Server
	db    *flakyDB
	store *grant.Store
	creds *grant.Credentials
	site  *htcapi.Provider
	now   time.Time
	mu    sync.Mutex
}

func (f *fixture) clock() time.Time { f.mu.Lock(); defer f.mu.Unlock(); return f.now }
func (f *fixture) advance(d time.Duration) {
	f.mu.Lock()
	f.now = f.now.Add(d)
	f.mu.Unlock()
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{api: htcapitest.Start(t, "iri", "secret"), now: time.Unix(1_800_000_000, 0)}
	f.api.SetExpiresIn(1000)
	key := make([]byte, crypt.KeySize)
	_, _ = rand.Read(key)
	sealer, err := crypt.NewAEAD(key)
	if err != nil {
		t.Fatal(err)
	}
	f.db = &flakyDB{Memory: store.NewMemory()}
	f.store = grant.NewStore(f.db, sealer)
	site, err := htcapi.New(htcapi.Config{Issuer: f.api.URL, HTTPClient: f.api.Client()})
	if err != nil {
		t.Fatal(err)
	}
	f.site = site
	f.creds = grant.New(grant.Options{ServiceUser: "htcondor-iri", Now: f.clock,
		Service: func(context.Context) (string, error) { return "service", nil }})
	f.creds.SetStore(f.store)
	f.creds.SetSite(grant.Site{Provider: site, ClientID: "iri", ClientSecret: "secret"})
	return f
}

// login gives the server a grant for user, as the web login does.
func (f *fixture) login(t *testing.T, user string) (access, refresh string) {
	t.Helper()
	access, refresh = f.api.Grant(user, loginScopes...)
	if err := f.creds.Login(context.Background(), user, htcapi.Tokens{AccessToken: access, RefreshToken: refresh, ExpiresIn: 1000}); err != nil {
		t.Fatalf("login: %v", err)
	}
	return access, refresh
}

func (f *fixture) stored(t *testing.T, user string) (grant.Grant, bool) {
	t.Helper()
	g, ok, err := f.store.Get(context.Background(), user)
	if err != nil {
		t.Fatal(err)
	}
	return g, ok
}

// TestLoginAndRefresh: the login's grant is stored sealed and its IDTOKEN
// used until a fifth of its life is left; then one refresh rotates the
// refresh token, which is stored before the new IDTOKEN is used.
func TestLoginAndRefresh(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	access, refresh := f.login(t, "alice")
	g, ok := f.stored(t, "alice")
	if !ok || g.RefreshToken != refresh || g.Issuer != f.api.URL {
		t.Fatalf("stored grant: found %v, same token %v, issuer %q", ok, g.RefreshToken == refresh, g.Issuer)
	}
	rows, err := f.db.Query(ctx, identity.Table, "true", 0)
	if err != nil || len(rows) != 1 {
		t.Fatalf("%d rows, %v", len(rows), err)
	}
	if strings.Contains(rows[0], refresh) {
		t.Fatal("the refresh token is stored in the clear")
	}
	checks := 0
	use := func(want string, what string) string {
		t.Helper()
		checks++
		tok, err := f.creds.UserToken(ctx, "alice")
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if want != "" && tok != want {
			t.Fatalf("%s: a different token", what)
		}
		return tok
	}
	use(access, "right after login")
	f.advance(799 * time.Second)
	use(access, "with more than a fifth left")
	if n := f.api.Refreshes(); n != 0 {
		t.Fatalf("%d refreshes before a fifth of the life was left", n)
	}
	f.advance(2 * time.Second)
	next := use("", "near expiry")
	if next == access || f.api.Refreshes() != 1 {
		t.Fatalf("near expiry: refreshed %d times, same token %v", f.api.Refreshes(), next == access)
	}
	g, _ = f.stored(t, "alice")
	if g.RefreshToken == refresh {
		t.Fatal("the rotated refresh token was not stored")
	}
	// The stored token is htcondor-api's current one.
	if _, err := f.site.Refresh(ctx, g.RefreshToken, "iri", "secret"); err != nil {
		t.Fatalf("the stored refresh token is not the current one: %v", err)
	}
	if checks != 3 {
		t.Fatalf("%d checks", checks)
	}
}

// TestConcurrentUserTokenRefreshesOnce: callers that all find the token
// near expiry wait for one refresh.
func TestConcurrentUserTokenRefreshesOnce(t *testing.T) {
	f := newFixture(t)
	f.login(t, "alice")
	f.advance(900 * time.Second)
	const n = 32
	toks := make([]string, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { toks[i], errs[i] = f.creds.UserToken(context.Background(), "alice") })
	}
	wg.Wait()
	for i := range n {
		if errs[i] != nil || toks[i] != toks[0] {
			t.Fatalf("caller %d: err %v, same token %v", i, errs[i], toks[i] == toks[0])
		}
	}
	if r := f.api.Refreshes(); r != 1 {
		t.Fatalf("%d callers made %d refreshes", n, r)
	}
	if f.api.LiveGrants("alice") != 1 {
		t.Fatal("the grant ended")
	}
}

// TestGrantEnded: invalid_grant deletes the grant and answers
// ErrGrantEnded; then the user has no grant.
func TestGrantEnded(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.login(t, "alice")
	f.advance(900 * time.Second)
	f.api.SetRefreshError("invalid_grant")
	_, err := f.creds.UserToken(ctx, "alice")
	if !errors.Is(err, grant.ErrGrantEnded) || !errors.Is(err, principal.ErrConnectionEnded) {
		t.Fatalf("refused refresh: %v", err)
	}
	if _, ok := f.stored(t, "alice"); ok {
		t.Fatal("the ended grant was kept")
	}
	if _, err := f.creds.UserToken(ctx, "alice"); !errors.Is(err, grant.ErrNoGrant) || !errors.Is(err, principal.ErrNotConnected) {
		t.Fatalf("after the grant ended: %v", err)
	}
	if _, err := f.creds.UserToken(ctx, "bob"); !errors.Is(err, grant.ErrNoGrant) {
		t.Fatalf("no login: %v", err)
	}
}

// TestTransientFailuresKeepTheGrant: htcondor-api unreachable, or
// answering outside OAuth2, or a client error, keeps the grant; a rotated
// token that cannot be stored is stored before anything else next time.
func TestTransientFailuresKeepTheGrant(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	_, refresh := f.login(t, "alice")
	f.advance(900 * time.Second)
	cases := 0
	for _, set := range []func(){
		func() { f.api.SetRefreshStatus(http.StatusServiceUnavailable) },
		func() { f.api.SetRefreshStatus(0); f.api.SetRefreshError("server_error") },
	} {
		set()
		cases++
		if _, err := f.creds.UserToken(ctx, "alice"); !errors.Is(err, grant.ErrUnavailable) {
			t.Fatalf("case %d: %v", cases, err)
		}
		if g, ok := f.stored(t, "alice"); !ok || g.RefreshToken != refresh {
			t.Fatalf("case %d: the grant was not kept", cases)
		}
	}
	f.api.SetRefreshError("")

	// htcondordb refuses the rotated token: the access token is not used,
	// and the rotation is stored first on the next call, with no second
	// refresh.
	f.db.failWrites.Store(true)
	if _, err := f.creds.UserToken(ctx, "alice"); !errors.Is(err, grant.ErrUnavailable) {
		t.Fatalf("unstorable rotation: %v", err)
	}
	f.db.failWrites.Store(false)
	tok, err := f.creds.UserToken(ctx, "alice")
	if err != nil || tok == "" {
		t.Fatalf("after htcondordb came back: %v", err)
	}
	if r := f.api.Refreshes(); r != 1 {
		t.Fatalf("%d refreshes", r)
	}
	g, _ := f.stored(t, "alice")
	if g.RefreshToken == refresh {
		t.Fatal("the pending rotation was not stored")
	}
	if f.api.LiveGrants("alice") != 1 {
		t.Fatal("the grant ended")
	}
	if cases != 2 {
		t.Fatalf("%d cases", cases)
	}
}

// TestReloginReplacesAndRevokes: a newer login's grant replaces the
// stored one, and the replaced refresh token is revoked.
func TestReloginReplacesAndRevokes(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	_, first := f.login(t, "alice")
	access, second := f.login(t, "alice")
	if g, _ := f.stored(t, "alice"); g.RefreshToken != second {
		t.Fatal("the newer grant was not stored")
	}
	revoked := f.api.Revoked()
	if len(revoked) != 1 || revoked[0] != first || f.api.LiveGrants("alice") != 1 {
		t.Fatalf("revoked %d tokens (the replaced one: %v), %d grants live", len(revoked), len(revoked) == 1 && revoked[0] == first, f.api.LiveGrants("alice"))
	}
	if tok, err := f.creds.UserToken(ctx, "alice"); err != nil || tok != access {
		t.Fatalf("after relogin: %v", err)
	}
}

// TestLoginRefusals: a login without a refresh token or with an opaque
// access token keeps nothing; the server's own account is no user.
func TestLoginRefusals(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	access, refresh := f.api.Grant("alice", loginScopes...)
	n := 0
	for _, c := range []struct {
		user string
		toks htcapi.Tokens
		want error
	}{
		{"alice", htcapi.Tokens{AccessToken: access}, grant.ErrNoRefreshToken},
		{"alice", htcapi.Tokens{AccessToken: "ory_at_opaque.sig", RefreshToken: refresh}, grant.ErrNotIDToken},
	} {
		n++
		if err := f.creds.Login(ctx, c.user, c.toks); !errors.Is(err, c.want) {
			t.Errorf("case %d: %v, want %v", n, err, c.want)
		}
	}
	if err := f.creds.Login(ctx, "htcondor-iri", htcapi.Tokens{AccessToken: access, RefreshToken: refresh}); err == nil {
		t.Error("a grant for the server's own account was kept")
	}
	if _, err := f.creds.UserToken(ctx, "htcondor-iri"); err == nil {
		t.Error("UserToken for the server's own account")
	}
	if _, ok := f.stored(t, "alice"); ok {
		t.Error("a refused login kept a grant")
	}
	if tok, err := f.creds.ServiceToken(ctx); err != nil || tok != "service" {
		t.Errorf("ServiceToken: %q %v", tok, err)
	}
	if n != 2 {
		t.Fatalf("%d cases", n)
	}
}

// TestStoreSharesTheLinksTable: a grant does not show as an identity
// link, and a sealed value moved to another user's ad does not open.
func TestStoreSharesTheLinksTable(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.login(t, "alice")
	links := identity.NewStore(f.db, -1, nil)
	l, err := links.List(ctx, identity.Filter{})
	if err != nil || len(l) != 0 {
		t.Fatalf("links: %d, %v", len(l), err)
	}
	if _, ok, err := links.Lookup(ctx, f.api.URL, "alice"); ok || err != nil {
		t.Fatalf("a grant answered a link lookup: %v %v", ok, err)
	}
	rows, _ := f.db.Query(ctx, grant.Table, "true", 0)
	if len(rows) != 1 {
		t.Fatalf("%d rows", len(rows))
	}
	moved := strings.ReplaceAll(rows[0], `"alice"`, `"bob"`)
	if _, err := f.db.ReplaceIf(ctx, grant.Table, "login-grant/bob", func(string, bool) bool { return true }, moved); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.stored(t, "bob"); ok {
		t.Fatal("alice's sealed token opened as bob's")
	}
}
