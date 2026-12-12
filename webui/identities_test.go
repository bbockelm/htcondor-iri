package webui

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bbockelm/htcondor-iri/account/directory"
	"github.com/bbockelm/htcondor-iri/auth"
	"github.com/bbockelm/htcondor-iri/auth/htcapi"
	"github.com/bbockelm/htcondor-iri/auth/htcapi/htcapitest"
	"github.com/bbockelm/htcondor-iri/identity"
	"github.com/bbockelm/htcondor-iri/internal/suspension"
	"github.com/bbockelm/htcondor-iri/store"
	"github.com/bbockelm/htcondor-iri/test/tokenissuer"
)

// dirBackend is an account directory whose disabled accounts a test sets.
type dirBackend struct {
	mu       sync.Mutex
	disabled map[string]string
	fail     error
}

func (d *dirBackend) Name() string { return "test" }
func (d *dirBackend) Bulk() bool   { return true }
func (d *dirBackend) Disabled(context.Context) (map[string]string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.fail != nil {
		return nil, d.fail
	}
	out := map[string]string{}
	for k, v := range d.disabled {
		out[k] = v
	}
	return out, nil
}
func (d *dirBackend) Lookup(ctx context.Context, u string) (directory.Record, error) {
	dis, err := d.Disabled(ctx)
	r, ok := dis[u]
	return directory.Record{Present: ok, Disabled: ok, Reason: r}, err
}
func (d *dirBackend) set(user, reason string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if reason == "" {
		delete(d.disabled, user)
	} else {
		d.disabled[user] = reason
	}
}

// clockFn is a settable clock shared by the server and the checker.
type clockFn struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clockFn) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clockFn) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// guarded returns a mod that checks accounts against d with a 30 s cache
// on clk.
func guarded(t *testing.T, d *dirBackend, clk *clockFn) (func(*Options), *directory.Checker, **Server) {
	t.Helper()
	srvRef := new(*Server)
	c, err := directory.New(directory.Options{Backend: d, TTL: 30 * time.Second, MaxStale: 120 * time.Second, Now: clk.now,
		OnChange: suspension.Hooks{
			EndSessions:  func(u string) int { return (*srvRef).RevokeUser(u) },
			CloseStreams: func(u string) { (*srvRef).CloseStreams(u) },
		}.OnChange()})
	if err != nil {
		t.Fatal(err)
	}
	return func(o *Options) {
		o.Guard = &suspension.Guard{Checker: c, Host: "ap.example.org"}
		o.Now = clk.now
	}, c, srvRef
}

// TestSuspendedSession: a session whose account the directory suspends is
// refused 403 on every route, including the token mint, and ends; one
// whose standing cannot be confirmed past the staleness bound answers
// 503; a suspended account cannot log in.
func TestSuspendedSession(t *testing.T) {
	d := &dirBackend{disabled: map[string]string{}}
	clk := &clockFn{t: time.Now()}
	mod, checker, ref := guarded(t, d, clk)
	e := newEnv(t, mod)
	*ref = e.srv
	if err := checker.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	b := e.browser()
	if loc := b.login("alice-sub", "/activity"); loc != "/activity" {
		t.Fatalf("login went to %s", loc)
	}
	csrf := b.csrfToken()
	if code := b.postStatus("/web/api/token", csrf, ""); code != http.StatusOK {
		t.Fatalf("mint as active alice: %d", code)
	}

	// Suspended: the next refresh ends the session.
	d.set("alice", "Account review")
	clk.add(31 * time.Second)
	if err := checker.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := e.srv.sessions.count(); n != 0 {
		t.Errorf("%d sessions left after the suspension", n)
	}
	if code := b.getJSON("/web/api/activity", nil); code != http.StatusUnauthorized {
		t.Errorf("activity after the suspension: %d", code)
	}
	// A new login is refused with "suspended".
	if loc := b.login("alice-sub", "/activity"); loc != "/?login_error=suspended" {
		t.Errorf("login of a suspended account went to %s", loc)
	}

	// bob logs in; his account is suspended between refreshes: the check
	// itself refuses him with the reason, and ends his session.
	bob := e.browser()
	bob.login("bob-sub", "/activity")
	d.set("bob", "Quota")
	clk.add(31 * time.Second)
	var body map[string]string
	if code := bob.getJSON("/web/api/activity", &body); code != http.StatusForbidden || body["error"] != "suspended" ||
		body["detail"] != "The account bob is suspended on ap.example.org: Quota" {
		t.Errorf("bob: %d %v", code, body)
	}
	if code := bob.getJSON("/web/api/activity", nil); code != http.StatusUnauthorized {
		t.Errorf("bob's session after the refusal: %d", code)
	}

	// The directory down past the staleness bound: 503 with Retry-After.
	ops := e.browser()
	ops.login("ops-sub", "/activity")
	d.fail = errors.New("schedd down")
	clk.add(121 * time.Second)
	resp := ops.do("GET", "/web/api/activity", nil)
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") != "30" {
		t.Errorf("directory down: %d %q", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	d.fail = nil
	if code := ops.getJSON("/web/api/activity", nil); code != http.StatusOK {
		t.Errorf("directory back: %d", code)
	}
}

// csrf returns the session's CSRF token.
func (b *browser) csrfToken() string {
	b.t.Helper()
	var s map[string]any
	b.getJSON("/web/api/session", &s)
	tok, _ := s["csrf_token"].(string)
	if tok == "" {
		b.t.Fatalf("no CSRF token: %v", s)
	}
	return tok
}

// post sends a POST (or another method, "METHOD path") with the CSRF
// token and a JSON body, and returns the status.
func (b *browser) postStatus(path, csrf, body string) int {
	resp := b.send("POST", path, csrf, body, nil)
	return resp.StatusCode
}

func (b *browser) send(method, path, csrf, body string, out any) *http.Response {
	b.t.Helper()
	req, err := http.NewRequest(method, b.e.http.URL+path, strings.NewReader(body))
	if err != nil {
		b.t.Fatal(err)
	}
	req.Header.Set("X-CSRF-Token", csrf)
	req.Header.Set("Content-Type", "application/json")
	for _, c := range b.cookies {
		req.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
	}
	resp, err := noRedirect.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	b.t.Cleanup(func() { _ = resp.Body.Close() })
	for _, c := range resp.Cookies() {
		if c.MaxAge < 0 {
			delete(b.cookies, c.Name)
		} else {
			b.cookies[c.Name] = c
		}
	}
	if out != nil {
		raw, _ := io.ReadAll(resp.Body)
		if err := json.Unmarshal(raw, out); err != nil {
			b.t.Fatalf("%s %s: %d %s", method, path, resp.StatusCode, raw)
		}
	}
	return resp
}

// siteEnv is the web interface logging in through a fake htcondor-api.
func siteEnv(t *testing.T, mods ...func(*Options)) (*env, *htcapitest.Server) {
	t.Helper()
	api := htcapitest.Start(t, "iri-site", "site-secret")
	p, err := htcapi.New(htcapi.Config{Name: "site", Issuer: api.URL, UIDDomain: "example.org", HTTPClient: api.Client()})
	if err != nil {
		t.Fatal(err)
	}
	e := newEnv(t, append([]func(*Options){func(o *Options) {
		o.Login = Login{Site: p, ProviderName: "site", ClientID: "iri-site", ClientSecret: "site-secret",
			Scopes: []string{"htcondor:identity"}, RedirectURL: o.PublicURL + "/login/callback"}
		o.Reserved = identity.Reserved{"root": true, "condor": true, "svc": true}
	}}, mods...)...)
	return e, api
}

// siteLogin runs a login through the fake htcondor-api and returns where
// the callback sent the browser.
func (b *browser) siteLogin() string {
	b.t.Helper()
	resp := b.do("GET", "/login?next=/files", nil)
	if resp.StatusCode != http.StatusFound {
		b.t.Fatalf("/login: %s", resp.Status)
	}
	r2, err := noRedirect.Get(resp.Header.Get("Location"))
	if err != nil {
		b.t.Fatal(err)
	}
	_ = r2.Body.Close()
	if r2.StatusCode != http.StatusFound {
		b.t.Fatalf("authorize: %s", r2.Status)
	}
	return b.callback(r2.Header.Get("Location"))
}

// TestSiteLogin: a login through htcondor-api redeems the code, asks
// whoami once, revokes the token, and makes a session for the account;
// whoami naming nobody, another domain or a reserved account is
// unmapped; a refused authorization is denied.
func TestSiteLogin(t *testing.T) {
	e, api := siteEnv(t)
	api.SetUser("alice@example.org")
	api.SetRefresh(true)
	b := e.browser()
	if loc := b.siteLogin(); loc != "/files" {
		t.Fatalf("login went to %s", loc)
	}
	var s map[string]any
	b.getJSON("/web/api/session", &s)
	if s["user"] != "alice" || s["provider"] != "site" {
		t.Errorf("session %v", s)
	}
	if api.Whoamis() != 1 || len(api.Revoked()) != 1 || api.Live() != 0 {
		t.Errorf("whoami %d, revoked %d, live %d", api.Whoamis(), len(api.Revoked()), api.Live())
	}
	if sc := api.Scopes(); len(sc) != 1 || sc[0] != "htcondor:identity" {
		t.Errorf("scopes %v", sc)
	}
	// The login keeps nothing from htcondor-api.
	e.srv.sessions.mu.Lock()
	for _, sess := range e.srv.sessions.m {
		if len(sess.mapClaims) != 0 {
			t.Errorf("session keeps claims %v", sess.mapClaims)
		}
	}
	e.srv.sessions.mu.Unlock()

	cases := 0
	for user, want := range map[string]string{
		"":                  "/?login_error=unmapped",
		"bob@elsewhere.org": "/?login_error=unmapped",
		"root":              "/?login_error=unmapped",
		"svc@example.org":   "/?login_error=unmapped",
		"bad name":          "/?login_error=unmapped",
		"carol":             "/files",
	} {
		api.SetUser(user)
		if loc := e.browser().siteLogin(); loc != want {
			t.Errorf("whoami %q: went to %s, want %s", user, loc, want)
		}
		cases++
	}
	api.SetDeny(true)
	if loc := e.browser().siteLogin(); loc != "/?login_error=denied" {
		t.Errorf("denied login went to %s", loc)
	}
	if len(api.Revoked()) != 1+cases {
		// Every login that reached the token endpoint revoked its token.
		t.Errorf("%d tokens revoked", len(api.Revoked()))
	}
	if api.Live() != 0 {
		t.Errorf("%d tokens left live", api.Live())
	}
}

// TestSiteLoginUnavailable: htcondor-api down is "unavailable".
func TestSiteLoginUnavailable(t *testing.T) {
	e, api := siteEnv(t)
	api.Close()
	resp := e.browser().do("GET", "/login", nil)
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/?login_error=unavailable" {
		t.Errorf("login with htcondor-api down: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
}

// linkEnv is the web interface with the stub issuer as a provider that
// takes links: token proofs for its API audience, or for linkAudience
// when set, and browser proofs with the link client.
type linkEnvT struct {
	*env
	store  *identity.Store
	linker *identity.Linker
	clk    *clockFn
}

const linkClient = "iri-link"

func newLinkEnv(t *testing.T, linkAudience string, mods ...func(*Options)) *linkEnvT {
	t.Helper()
	clk := &clockFn{t: time.Now()}
	le := &linkEnvT{clk: clk, store: identity.NewStore(store.NewMemory(), -1, nil)}
	var issuerURL string
	le.linker = identity.NewLinker(identity.LinkerOptions{
		Store:    le.store,
		Reserved: func() identity.Reserved { return identity.Reserved{"root": true, "condor": true} },
		Enabled:  func(p string) (string, bool) { return issuerURL, p == "stub" },
		Now:      clk.now,
	})
	le.env = newEnv(t, append([]func(*Options){func(o *Options) {
		issuerURL = o.Login.Provider.Issuer()
		o.Now = clk.now
		prov := o.Login.Provider
		o.Linking = Linking{
			Linker: le.linker, RedirectURL: o.PublicURL + "/link/callback",
			Providers: func() []LinkProvider {
				return []LinkProvider{{Prover: prov, Settings: auth.LinkSettings{
					Provider: "stub", Type: "oidc", Issuer: issuerURL, Enabled: true, ClientID: linkClient,
					MaxAge: 300 * time.Second, RequireAuthTime: true, TokenMaxAge: 300 * time.Second, Audience: linkAudience, Leeway: 30 * time.Second,
				}}}
			},
		}
	}}, mods...)...)
	return le
}

// mint signs a token of the stub issuer.
func (le *linkEnvT) mint(t *testing.T, tok tokenissuer.Token) string {
	t.Helper()
	s, err := le.iss.Mint(tok)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func tokenBody(tok string) string {
	b, _ := json.Marshal(map[string]string{"provider": "stub", "token": tok})
	return string(b)
}

// TestTokenProof: a fresh token of the provider's audience proves an
// identity; the link is written only on confirmation; then the identity
// maps through the link. A stale token, a wrong audience, a test key's
// token and a jti used before are refused, each with its reason.
func TestTokenProof(t *testing.T) {
	le := newLinkEnv(t, "")
	b := le.browser()
	b.login("alice-sub", "/activity")
	csrf := b.csrfToken()

	var got map[string]any
	tok := le.mint(t, tokenissuer.Token{Subject: "cilogon-123", Audience: []string{"https://iri.test"}, ID: "jti-1",
		Extra: map[string]any{"email": "alice@example.edu"}})
	if resp := b.send("POST", "/web/api/identities/link-token", csrf, tokenBody(tok), &got); resp.StatusCode != http.StatusOK {
		t.Fatalf("link-token: %d %v", resp.StatusCode, got)
	}
	p, _ := got["pending"].(map[string]any)
	if p["subject"] != "cilogon-123" || p["account"] != "alice" || p["email"] != "alice@example.edu" || p["via"] != "token" {
		t.Errorf("pending %v", got)
	}
	if links, _ := le.store.List(context.Background(), identity.Filter{}); len(links) != 0 {
		t.Fatalf("a link was written before the confirmation: %v", links)
	}
	// Another session cannot confirm alice's proof.
	other := le.browser()
	other.login("bob-sub", "/activity")
	other.cookies[proofCookie] = b.cookies[proofCookie]
	if resp := other.send("POST", "/web/api/identities/confirm", other.csrfToken(), "", nil); resp.StatusCode != http.StatusConflict {
		t.Errorf("bob confirming alice's proof: %d", resp.StatusCode)
	}
	if resp := b.send("POST", "/web/api/identities/confirm", csrf, "", &got); resp.StatusCode != http.StatusOK {
		t.Fatalf("confirm: %d %v", resp.StatusCode, got)
	}
	if u, ok, _ := le.store.LinkedUser(context.Background(), le.iss.URL(), "cilogon-123"); !ok || u != "alice" {
		t.Fatalf("not linked: %q %v", u, ok)
	}
	// The same token again: refused (its jti proved a link).
	var refusal map[string]string
	b.send("POST", "/web/api/identities/link-token", csrf, tokenBody(tok), nil)
	if resp := b.send("POST", "/web/api/identities/confirm", csrf, "", &refusal); resp.StatusCode != http.StatusUnprocessableEntity || refusal["error"] != identity.ReasonVerification {
		t.Errorf("reused jti: %d %v", resp.StatusCode, refusal)
	}
	// bob cannot take it.
	tokB := le.mint(t, tokenissuer.Token{Subject: "cilogon-123", Audience: []string{"https://iri.test"}})
	other.send("POST", "/web/api/identities/link-token", other.csrfToken(), tokenBody(tokB), nil)
	if resp := other.send("POST", "/web/api/identities/confirm", other.csrfToken(), "", &refusal); resp.StatusCode != http.StatusConflict || refusal["error"] != identity.ReasonTaken {
		t.Errorf("bob relinking: %d %v", resp.StatusCode, refusal)
	}

	cases := 0
	for name, c := range map[string]struct {
		tok    tokenissuer.Token
		reason string
	}{
		"stale iat":       {tokenissuer.Token{Subject: "s1", Audience: []string{"https://iri.test"}, Extra: map[string]any{"iat": time.Now().Add(-301 * time.Second).Unix()}}, identity.ReasonStale},
		"stale auth_time": {tokenissuer.Token{Subject: "s2", Audience: []string{"https://iri.test"}, Extra: map[string]any{"auth_time": time.Now().Add(-400 * time.Second).Unix()}}, identity.ReasonStale},
		"no iat":          {tokenissuer.Token{Subject: "s3", Audience: []string{"https://iri.test"}, Extra: map[string]any{"iat": nil}}, identity.ReasonStale},
		"wrong audience":  {tokenissuer.Token{Subject: "s4", Audience: []string{"https://other.example.org"}}, identity.ReasonVerification},
		"expired":         {tokenissuer.Token{Subject: "s5", Audience: []string{"https://iri.test"}, Bad: tokenissuer.Expired}, identity.ReasonVerification},
		"bad signature":   {tokenissuer.Token{Subject: "s6", Audience: []string{"https://iri.test"}, Bad: tokenissuer.WrongKey}, identity.ReasonVerification},
	} {
		var r map[string]string
		resp := b.send("POST", "/web/api/identities/link-token", csrf, tokenBody(le.mint(t, c.tok)), &r)
		if resp.StatusCode != http.StatusUnprocessableEntity || r["error"] != c.reason {
			t.Errorf("%s: %d %v", name, resp.StatusCode, r)
		}
		cases++
	}
	if cases != 6 {
		t.Fatalf("%d cases", cases)
	}
}

// TestLinkAudience: with LINK_AUDIENCE a token proof must carry exactly
// it; a token for the API audience is refused.
func TestLinkAudience(t *testing.T) {
	le := newLinkEnv(t, "https://iri.test/link")
	b := le.browser()
	b.login("alice-sub", "/activity")
	csrf := b.csrfToken()
	var r map[string]any
	api := le.mint(t, tokenissuer.Token{Subject: "s", Audience: []string{"https://iri.test"}})
	if resp := b.send("POST", "/web/api/identities/link-token", csrf, tokenBody(api), &r); resp.StatusCode != http.StatusUnprocessableEntity {
		t.Errorf("API-audience token as a link proof: %d %v", resp.StatusCode, r)
	}
	link := le.mint(t, tokenissuer.Token{Subject: "s", Audience: []string{"https://iri.test/link"}})
	if resp := b.send("POST", "/web/api/identities/link-token", csrf, tokenBody(link), &r); resp.StatusCode != http.StatusOK {
		t.Errorf("link-audience token: %d %v", resp.StatusCode, r)
	}
}

// TestLinkSessionAge: a login older than the session bound must log in
// again to link.
func TestLinkSessionAge(t *testing.T) {
	le := newLinkEnv(t, "")
	b := le.browser()
	b.login("alice-sub", "/activity")
	csrf := b.csrfToken()
	le.clk.add(DefaultLinkSessionMaxAge + time.Second)
	var r map[string]string
	tok := le.mint(t, tokenissuer.Token{Subject: "s", Audience: []string{"https://iri.test"}})
	if resp := b.send("POST", "/web/api/identities/link-token", csrf, tokenBody(tok), &r); resp.StatusCode != http.StatusUnauthorized || r["error"] != "login_again" {
		t.Errorf("old session: %d %v", resp.StatusCode, r)
	}
	if resp := b.send("POST", "/web/api/identities/link", csrf, `{"provider":"stub"}`, &r); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("old session, browser proof: %d", resp.StatusCode)
	}
	if resp := b.send("POST", "/web/api/identities/link-token", "wrong", tokenBody(tok), nil); resp.StatusCode != http.StatusForbidden {
		t.Errorf("no CSRF token: %d", resp.StatusCode)
	}
}

// TestBrowserProof: a fresh login at the issuer, with prompt=login and
// max_age, proves the identity; an ID token whose auth_time predates the
// link's start is stale; a callback in another session is refused.
func TestBrowserProof(t *testing.T) {
	le := newLinkEnv(t, "")
	b := le.browser()
	b.login("alice-sub", "/activity")
	csrf := b.csrfToken()

	start := func() string {
		var r map[string]string
		if resp := b.send("POST", "/web/api/identities/link", csrf, `{"provider":"stub"}`, &r); resp.StatusCode != http.StatusOK {
			t.Fatalf("link: %d %v", resp.StatusCode, r)
		}
		u, _ := url.Parse(r["url"])
		q := u.Query()
		if q.Get("prompt") != "login" || q.Get("max_age") != "300" || q.Get("client_id") != linkClient || q.Get("nonce") == "" ||
			q.Get("redirect_uri") != le.http.URL+"/link/callback" {
			t.Errorf("authorization request %v", q)
		}
		return r["url"]
	}
	cb := b.authorize(start(), "cilogon-9", "allow")
	if loc := b.callback(cb); loc != "/identities?confirm=1" {
		t.Fatalf("callback went to %s", loc)
	}
	var p map[string]any
	b.getJSON("/web/api/identities/pending", &p)
	if pend, _ := p["pending"].(map[string]any); pend["subject"] != "cilogon-9" || pend["via"] != "browser" {
		t.Fatalf("pending %v", p)
	}
	if resp := b.send("POST", "/web/api/identities/confirm", csrf, "", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("confirm: %d", resp.StatusCode)
	}
	var list struct {
		Links []identity.Link `json:"links"`
	}
	b.getJSON("/web/api/identities", &list)
	if len(list.Links) != 1 || list.Links[0].Via != identity.ViaBrowser || list.Links[0].Subject != "cilogon-9" {
		t.Fatalf("links %+v", list.Links)
	}

	// An ID token carrying another nonce is refused.
	u, _ := url.Parse(start())
	q := u.Query()
	q.Set("nonce", "not-the-links")
	u.RawQuery = q.Encode()
	if loc := b.callback(b.authorize(u.String(), "cilogon-nonce", "allow")); loc != "/identities?link_error=verification" {
		t.Errorf("another nonce went to %s", loc)
	}
	// A login at the issuer from before the link began is stale.
	le.iss.SetSubjectClaims("cilogon-old", map[string]any{"auth_time": time.Now().Add(-time.Hour).Unix()})
	cb = b.authorize(start(), "cilogon-old", "allow")
	if loc := b.callback(cb); loc != "/identities?link_error=stale" {
		t.Errorf("stale login went to %s", loc)
	}
	// No auth_time: refused while LINK_REQUIRE_AUTH_TIME holds.
	le.iss.SetSubjectClaims("cilogon-noat", map[string]any{"auth_time": nil})
	cb = b.authorize(start(), "cilogon-noat", "allow")
	if loc := b.callback(cb); loc != "/identities?link_error=stale" {
		t.Errorf("no auth_time went to %s", loc)
	}
	// The callback reaches a browser with another session: expired.
	url1 := start()
	bob := le.browser()
	bob.login("bob-sub", "/activity")
	bob.cookies[linkCookie] = b.cookies[linkCookie]
	if loc := bob.callback(b.authorize(url1, "cilogon-x", "allow")); loc != "/identities?link_error=expired" {
		t.Errorf("another session's callback went to %s", loc)
	}
	// Unlink, by the owner only.
	id := list.Links[0].ID
	if resp := bob.send("DELETE", "/web/api/identities/"+id, bob.csrfToken(), "", nil); resp.StatusCode != http.StatusNotFound {
		t.Errorf("bob unlinking alice's link: %d", resp.StatusCode)
	}
	if resp := b.send("DELETE", "/web/api/identities/"+id, csrf, "", nil); resp.StatusCode != http.StatusOK {
		t.Errorf("unlink: %d", resp.StatusCode)
	}
	b.getJSON("/web/api/identities", &list)
	if len(list.Links) != 0 {
		t.Errorf("links after the unlink %+v", list.Links)
	}
}

func TestPairwiseOnly(t *testing.T) {
	for _, c := range []struct {
		types []string
		want  bool
	}{{nil, false}, {[]string{"public"}, false}, {[]string{"pairwise", "public"}, false}, {[]string{"pairwise"}, true}} {
		if got := pairwiseOnly(c.types); got != c.want {
			t.Errorf("%v: %v", c.types, got)
		}
	}
}
