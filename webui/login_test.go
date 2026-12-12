package webui

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/bbockelm/htcondor-iri/auth/oidc"
)

type sessionInfo struct {
	LoggedIn  bool   `json:"logged_in"`
	User      string `json:"user"`
	Provider  string `json:"provider"`
	Admin     bool   `json:"admin"`
	CSRFToken string `json:"csrf_token"`
}

func (b *browser) session() sessionInfo {
	b.t.Helper()
	var s sessionInfo
	if code := b.getJSON("/web/api/session", &s); code != http.StatusOK {
		b.t.Fatalf("/web/api/session: %d", code)
	}
	return s
}

func TestLogin(t *testing.T) {
	e := newEnv(t)
	b := e.browser()
	if b.session().LoggedIn {
		t.Fatal("logged in before logging in")
	}

	resp := b.do("GET", "/login?next="+url.QueryEscape("/activity/job/90.0"), nil)
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("/login: %s", resp.Status)
	}
	authz, _ := url.Parse(resp.Header.Get("Location"))
	q := authz.Query()
	if !strings.HasPrefix(authz.String(), e.iss.URL()+"/authorize?") ||
		q.Get("client_id") != testClientID || q.Get("redirect_uri") != e.http.URL+"/login/callback" ||
		q.Get("response_type") != "code" || q.Get("scope") != "openid" ||
		q.Get("code_challenge_method") != "S256" || len(q.Get("code_challenge")) != 43 ||
		q.Get("state") == "" || q.Get("nonce") == "" || q.Get("state") == q.Get("nonce") {
		t.Fatalf("authorization request: %s", authz)
	}
	lc := b.cookies[loginCookie]
	// The login cookie carries the state, nonce and verifier sealed: none
	// of them readable in it.
	if lc == nil || strings.Contains(lc.Value, q.Get("state")) || strings.Contains(lc.Value, q.Get("nonce")) || !lc.HttpOnly || !lc.Secure || lc.SameSite != http.SameSiteLaxMode || lc.Path != "/" {
		t.Fatalf("login cookie: %+v", lc)
	}

	next := b.callback(b.authorize(authz.String(), "alice-sub", "allow"))
	if next != "/activity/job/90.0" {
		t.Errorf("after login: %q, want the next path", next)
	}
	if _, ok := b.cookies[loginCookie]; ok {
		t.Error("login cookie kept after the callback")
	}
	c := b.cookies[sessionCookie]
	if c == nil {
		t.Fatal("no session cookie")
	}
	if !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteLaxMode || c.Path != "/" || c.Domain != "" ||
		!strings.HasPrefix(c.Name, "__Host-") || c.MaxAge != int((8*time.Hour).Seconds()) {
		t.Errorf("session cookie: %+v", c)
	}
	s := b.session()
	if !s.LoggedIn || s.User != "alice" || s.Provider != "stub" || s.Admin || len(s.CSRFToken) < 32 {
		t.Errorf("session: %+v", s)
	}
	// The cookie is the session's key, never the CSRF token.
	if s.CSRFToken == c.Value {
		t.Error("CSRF token equals the session cookie")
	}

	if got := e.browser().login("ops-sub", ""); got != "/activity" {
		t.Errorf("default next = %q", got)
	}
}

// TestLoginRefused: every way a callback can be wrong ends at the home
// page with an error and no session.
func TestLoginRefused(t *testing.T) {
	e := newEnv(t)
	start := func(b *browser) string {
		resp := b.do("GET", "/login", nil)
		return resp.Header.Get("Location")
	}
	cases := []struct {
		name string
		run  func(b *browser) string // returns the callback's redirect
		want string
	}{
		{"no login cookie", func(b *browser) string {
			cb := b.authorize(start(b), "alice-sub", "allow")
			delete(b.cookies, loginCookie)
			return b.callback(cb)
		}, "expired"},
		{"another login's state", func(b *browser) string {
			other := e.browser()
			cb := other.authorize(start(other), "alice-sub", "allow")
			start(b) // this browser's own login, with its own state
			return b.callback(cb)
		}, "expired"},
		{"replayed callback, cookie and all", func(b *browser) string {
			cb := b.authorize(start(b), "alice-sub", "allow")
			sealed := *b.cookies[loginCookie]
			b.callback(cb)
			delete(b.cookies, sessionCookie)
			b.cookies[loginCookie] = &sealed
			return b.callback(cb) // the issuer's code is single-use
		}, "failed"},
		{"a state in place of the sealed cookie", func(b *browser) string {
			authz := start(b)
			cb := b.authorize(authz, "alice-sub", "allow")
			u, _ := url.Parse(authz)
			b.cookies[loginCookie] = &http.Cookie{Name: loginCookie, Value: u.Query().Get("state")}
			return b.callback(cb)
		}, "expired"},
		{"altered cookie", func(b *browser) string {
			cb := b.authorize(start(b), "alice-sub", "allow")
			v := []byte(b.cookies[loginCookie].Value)
			if i := len(v) / 2; v[i] == 'A' {
				v[i] = 'B'
			} else {
				v[i] = 'A'
			}
			b.cookies[loginCookie] = &http.Cookie{Name: loginCookie, Value: string(v)}
			return b.callback(cb)
		}, "expired"},
		{"denied at the issuer", func(b *browser) string {
			return b.callback(b.authorize(start(b), "alice-sub", "deny"))
		}, "denied"},
		{"unmapped identity", func(b *browser) string {
			return b.callback(b.authorize(start(b), "nobody-sub", "allow"))
		}, "unmapped"},
		{"forged code", func(b *browser) string {
			cb, _ := url.Parse(b.authorize(start(b), "alice-sub", "allow"))
			q := cb.Query()
			q.Set("code", "forged")
			cb.RawQuery = q.Encode()
			return b.callback(cb.String())
		}, "failed"},
	}
	for _, c := range cases {
		b := e.browser()
		got := c.run(b)
		if got != "/?login_error="+c.want {
			t.Errorf("%s: redirected to %q, want login_error=%s", c.name, got, c.want)
		}
		if _, ok := b.cookies[sessionCookie]; ok {
			t.Errorf("%s: session cookie set", c.name)
		}
		if b.session().LoggedIn {
			t.Errorf("%s: logged in", c.name)
		}
	}
	if len(cases) != 8 {
		t.Fatal("cases lost")
	}
}

func TestLoginWrongClientSecret(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Login.ClientSecret = "not-the-secret" })
	b := e.browser()
	if got := b.login("alice-sub", ""); got != "/?login_error=failed" {
		t.Errorf("redirected to %q", got)
	}
	if b.session().LoggedIn {
		t.Error("logged in with the wrong client secret")
	}
}

func TestLocalPath(t *testing.T) {
	for in, want := range map[string]string{
		"":                          "/activity",
		"/admin":                    "/admin",
		"/activity/job/1.0?x":       "/activity/job/1.0?x",
		"//elsewhere.example.com/x": "/activity",
		"/\\elsewhere.example.com":  "/activity",
		"https://elsewhere.example": "/activity",
		"javascript:alert(1)":       "/activity",
		"admin":                     "/activity",
		"/a\r\nSet-Cookie: x":       "/activity",
	} {
		if got := localPath(in); got != want {
			t.Errorf("localPath(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLogout(t *testing.T) {
	e := newEnv(t)
	b := e.browser()
	b.login("alice-sub", "")
	csrf := b.session().CSRFToken
	origin := e.http.URL
	refused := []http.Header{
		{},
		{"X-Csrf-Token": {"wrong"}},
		{"X-Csrf-Token": {csrf}, "Origin": {"https://elsewhere.example.com"}},
		{"X-Csrf-Token": {csrf}, "Sec-Fetch-Site": {"cross-site"}},
		{"X-Csrf-Token": {csrf}, "Origin": {origin}, "Sec-Fetch-Site": {"same-site"}},
	}
	for _, h := range refused {
		if resp := b.do("POST", "/logout", h); resp.StatusCode != http.StatusForbidden {
			t.Errorf("logout with %v: %s", h, resp.Status)
		}
		if !b.session().LoggedIn {
			t.Fatalf("logout with %v ended the session", h)
		}
	}
	if resp := b.do("GET", "/logout", nil); resp.StatusCode == http.StatusNoContent || !b.session().LoggedIn {
		t.Errorf("GET /logout: %s", resp.Status)
	}
	old := b.cookies[sessionCookie].Value
	resp := b.do("POST", "/logout", http.Header{"X-Csrf-Token": {csrf}, "Origin": {origin}, "Sec-Fetch-Site": {"same-origin"}})
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("logout: %s", resp.Status)
	}
	if _, ok := b.cookies[sessionCookie]; ok {
		t.Error("session cookie not cleared")
	}
	// The old cookie no longer works.
	b.cookies[sessionCookie] = &http.Cookie{Name: sessionCookie, Value: old}
	if b.session().LoggedIn {
		t.Error("session still valid after logout")
	}
}

func TestSessionExpires(t *testing.T) {
	now := time.Unix(1700001000, 0)
	e := newEnv(t, func(o *Options) {
		o.SessionLifetime = time.Hour
		o.Now = func() time.Time { return now }
	})
	b := e.browser()
	b.login("alice-sub", "")
	if !b.session().LoggedIn {
		t.Fatal("not logged in")
	}
	now = now.Add(time.Hour + time.Second)
	if b.session().LoggedIn {
		t.Error("session outlived its lifetime")
	}
	if code := b.getJSON("/web/api/activity", nil); code != http.StatusUnauthorized {
		t.Errorf("activity after expiry: %d", code)
	}
}

// TestMountKeepsTheAPI: the API's paths reach the API handler as they
// came, and a session cookie is no credential there.
func TestMountKeepsTheAPI(t *testing.T) {
	e := newEnv(t)
	var sawAuth []string
	e.http.Config.Handler = e.srv.Mount(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAuth = append(sawAuth, r.Header.Get("Authorization"))
		if r.Header.Get("Authorization") == "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusTeapot)
	}))
	b := e.browser()
	b.login("alice-sub", "")
	for _, p := range []string{"/api/v2/facility", "/api", "/openapi.json"} {
		if resp := b.do("GET", p, nil); resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s with a session cookie: %s", p, resp.Status)
		}
	}
	if resp := b.do("GET", "/api/v2/facility", http.Header{"Authorization": {"Bearer x"}}); resp.StatusCode != http.StatusTeapot {
		t.Errorf("bearer request not passed to the API: %s", resp.Status)
	}
	if len(sawAuth) != 4 {
		t.Errorf("API handler saw %d requests, want 4", len(sawAuth))
	}
	// Web routes are not the API's.
	if resp := b.do("GET", "/web/api/session", nil); resp.StatusCode != http.StatusOK {
		t.Errorf("/web/api/session: %s", resp.Status)
	}
	if len(sawAuth) != 4 {
		t.Error("a web route reached the API handler")
	}
}

func TestNewRefusesBadOptions(t *testing.T) {
	e := newEnv(t)
	good := e.srv.o
	for name, mod := range map[string]func(*Options){
		"path in public URL": func(o *Options) { o.PublicURL = "https://iri.test/x" },
		"no scheme":          func(o *Options) { o.PublicURL = "iri.test" },
		"no provider":        func(o *Options) { o.Login.Provider = nil },
		"no client id":       func(o *Options) { o.Login.ClientID = "" },
		"no redirect":        func(o *Options) { o.Login.RedirectURL = "" },
		"provider without discovery": func(o *Options) {
			p, err := oidc.New(oidc.Config{Name: "keys-only", Issuer: e.iss.URL(), JWKSURL: e.iss.JWKSURL(), Audiences: []string{"a"}, Mapfile: "/dev/null"})
			if err != nil {
				t.Fatal(err)
			}
			o.Login.Provider = p
		},
	} {
		o := good
		mod(&o)
		if _, err := New(o); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
