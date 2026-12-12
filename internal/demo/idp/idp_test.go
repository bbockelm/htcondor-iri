package idp

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/bbockelm/htcondor-iri/auth/oidc"
)

const (
	webClient = "web"
	cliClient = "cli"
	password  = "s3cret-demo"
	audience  = "http://localhost:1/"
)

type fixture struct {
	srv      *httptest.Server
	idp      *IdP
	issuer   string
	redirect string
	client   *http.Client // does not follow redirects
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{}
	mux := http.NewServeMux()
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	f.issuer = f.srv.URL + "/idp"
	f.redirect = f.srv.URL + "/login/callback"
	key, err := LoadOrCreateKey(filepath.Join(t.TempDir(), "key.json"))
	if err != nil {
		t.Fatal(err)
	}
	f.idp, err = New(Options{
		Issuer: f.issuer, Users: []string{"alice", "bob"}, Password: password, Key: key, Audience: audience,
		Clients: []Client{{ID: webClient, RedirectURIs: []string{f.redirect}}, {ID: cliClient, Password: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	mux.Handle("/idp/", http.StripPrefix("/idp", f.idp.Handler()))
	f.client = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return f
}

// authenticator is the server's own oidc provider configured as the demo
// configures it, with the demo's mapfile.
func (f *fixture) authenticator(t *testing.T) *oidc.Authenticator {
	t.Helper()
	mf := filepath.Join(t.TempDir(), "users.map")
	if err := os.WriteFile(mf, []byte(MapfileLine(f.issuer, "alice")+MapfileLine(f.issuer, "bob")), 0o600); err != nil {
		t.Fatal(err)
	}
	a, err := oidc.New(oidc.Config{Name: "demo", Issuer: f.issuer, Audiences: []string{audience}, Mapfile: mf})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func (f *fixture) postForm(t *testing.T, path string, v url.Values) (*http.Response, []byte) {
	t.Helper()
	resp, err := f.client.PostForm(f.issuer+path, v)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, b
}

func challenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func (f *fixture) authzParams(verifier string) url.Values {
	return url.Values{
		"response_type": {"code"}, "client_id": {webClient}, "redirect_uri": {f.redirect},
		"scope": {"openid profile"}, "state": {"st-1"}, "nonce": {"n-1"},
		"code_challenge": {challenge(verifier)}, "code_challenge_method": {"S256"},
	}
}

func TestDiscoveryAndJWKS(t *testing.T) {
	f := newFixture(t)
	resp, err := http.Get(f.issuer + DiscoveryPath)
	if err != nil {
		t.Fatal(err)
	}
	var d map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&d)
	resp.Body.Close()
	for k, want := range map[string]string{
		"issuer": f.issuer, "authorization_endpoint": f.issuer + AuthorizePath,
		"token_endpoint": f.issuer + TokenPath, "jwks_uri": f.issuer + JWKSPath,
	} {
		if d[k] != want {
			t.Errorf("%s = %v, want %s", k, d[k], want)
		}
	}
	resp, err = http.Get(f.issuer + JWKSPath)
	if err != nil {
		t.Fatal(err)
	}
	var set jose.JSONWebKeySet
	_ = json.NewDecoder(resp.Body).Decode(&set)
	resp.Body.Close()
	if len(set.Keys) != 1 || !set.Keys[0].IsPublic() || set.Keys[0].Algorithm != "ES256" {
		t.Fatalf("JWKS = %+v, want one public ES256 key", set.Keys)
	}
}

func TestCodeFlowWithPKCE(t *testing.T) {
	f := newFixture(t)
	verifier := "a-verifier-that-is-long-enough-for-pkce-0123456789"
	q := f.authzParams(verifier)

	resp, err := f.client.Get(f.issuer + AuthorizePath + "?" + q.Encode())
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(page), `value="alice"`) || !strings.Contains(string(page), `value="bob"`) {
		t.Fatalf("sign-in page: %d, users missing:\n%s", resp.StatusCode, page)
	}

	// A wrong password shows the page again; no code.
	bad := url.Values{}
	for k, v := range q {
		bad[k] = v
	}
	bad.Set("username", "alice")
	bad.Set("password", "wrong")
	bad.Set("decision", "allow")
	r, body := f.postForm(t, AuthorizePath, bad)
	if r.StatusCode != http.StatusUnauthorized || r.Header.Get("Location") != "" || !strings.Contains(string(body), "wrong password") {
		t.Fatalf("wrong password: %d %q", r.StatusCode, r.Header.Get("Location"))
	}

	good := bad
	good.Set("password", password)
	r, _ = f.postForm(t, AuthorizePath, good)
	loc, err := url.Parse(r.Header.Get("Location"))
	if r.StatusCode != http.StatusFound || err != nil || !strings.HasPrefix(loc.String(), f.redirect+"?") {
		t.Fatalf("sign-in: %d Location %q", r.StatusCode, r.Header.Get("Location"))
	}
	code := loc.Query().Get("code")
	if code == "" || loc.Query().Get("state") != "st-1" {
		t.Fatalf("callback query %v", loc.Query())
	}

	exchange := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "client_id": {webClient}, "redirect_uri": {f.redirect}}
	exchange.Set("code_verifier", "not-the-verifier")
	r, body = f.postForm(t, TokenPath, exchange)
	if r.StatusCode != 400 || !strings.Contains(string(body), "invalid_grant") {
		t.Fatalf("wrong verifier: %d %s", r.StatusCode, body)
	}
	// A failed redemption used the code up; start again.
	r, _ = f.postForm(t, AuthorizePath, good)
	loc, _ = url.Parse(r.Header.Get("Location"))
	exchange.Set("code", loc.Query().Get("code"))
	exchange.Set("code_verifier", verifier)
	r, body = f.postForm(t, TokenPath, exchange)
	var tok struct {
		AccessToken string `json:"access_token"`
		IDToken     string `json:"id_token"`
		TokenType   string `json:"token_type"`
	}
	if r.StatusCode != 200 || json.Unmarshal(body, &tok) != nil || tok.AccessToken == "" || tok.IDToken == "" || tok.TokenType != "Bearer" {
		t.Fatalf("exchange: %d (token type %q, access token %v, ID token %v)", r.StatusCode, tok.TokenType, tok.AccessToken != "", tok.IDToken != "")
	}
	if r, _ := f.postForm(t, TokenPath, exchange); r.StatusCode != 400 {
		t.Fatalf("a code redeemed twice: %d", r.StatusCode)
	}

	// The access token is one the server's oidc provider accepts and maps
	// through the mapfile; the ID token is for the client, with the nonce.
	p, err := f.authenticator(t).Authenticate(context.Background(), tok.AccessToken)
	if err != nil || p.LocalUser != "alice" || p.Subject != Subject("alice") {
		t.Fatalf("access token: %+v %v", p, err)
	}
	if _, err := f.authenticator(t).Authenticate(context.Background(), tok.IDToken); err == nil {
		t.Fatal("the ID token was accepted as a bearer token")
	}
	parsed, err := jwt.ParseSigned(tok.IDToken, []jose.SignatureAlgorithm{jose.ES256})
	if err != nil {
		t.Fatal(err)
	}
	var claims map[string]any
	if err := parsed.Claims(f.idp.o.Key.Public().Key, &claims); err != nil {
		t.Fatal(err)
	}
	if claims["aud"] != webClient || claims["nonce"] != "n-1" || claims["sub"] != Subject("alice") || claims["iss"] != f.issuer {
		t.Fatalf("ID token claims %v", claims)
	}
}

func TestAuthorizeRefusals(t *testing.T) {
	f := newFixture(t)
	verifier := "another-verifier-long-enough-0123456789-abcdefghij"
	cases := []struct {
		name   string
		change func(url.Values)
		status int
		errc   string // error= in the redirect
	}{
		{"unknown client", func(v url.Values) { v.Set("client_id", "nobody") }, 400, ""},
		{"unregistered redirect", func(v url.Values) { v.Set("redirect_uri", "http://elsewhere.example.com/cb") }, 400, ""},
		{"cli client has no redirect", func(v url.Values) { v.Set("client_id", cliClient) }, 400, ""},
		{"no PKCE", func(v url.Values) { v.Del("code_challenge") }, 302, "invalid_request"},
		{"plain PKCE", func(v url.Values) { v.Set("code_challenge_method", "plain") }, 302, "invalid_request"},
		{"no openid", func(v url.Values) { v.Set("scope", "profile") }, 302, "invalid_scope"},
		{"token response", func(v url.Values) { v.Set("response_type", "token") }, 302, "unsupported_response_type"},
		{"denied", func(v url.Values) { v.Set("decision", "deny") }, 302, "access_denied"},
		{"unknown user", func(v url.Values) { v.Set("username", "mallory") }, 401, ""},
	}
	for _, c := range cases {
		v := f.authzParams(verifier)
		v.Set("username", "bob")
		v.Set("password", password)
		v.Set("decision", "allow")
		c.change(v)
		r, _ := f.postForm(t, AuthorizePath, v)
		loc, _ := url.Parse(r.Header.Get("Location"))
		if r.StatusCode != c.status || (c.errc != "" && loc.Query().Get("error") != c.errc) || (c.errc == "" && r.Header.Get("Location") != "") {
			t.Errorf("%s: %d Location %q", c.name, r.StatusCode, r.Header.Get("Location"))
		}
		if c.errc != "" && loc.Query().Get("code") != "" {
			t.Errorf("%s: a code was issued", c.name)
		}
	}
	if len(cases) != 9 {
		t.Fatalf("ran %d cases", len(cases))
	}
}

func TestPasswordGrant(t *testing.T) {
	f := newFixture(t)
	grant := func(client, user, pw string) (int, map[string]any) {
		r, b := f.postForm(t, TokenPath, url.Values{"grant_type": {"password"}, "client_id": {client}, "username": {user}, "password": {pw}})
		var out map[string]any
		_ = json.Unmarshal(b, &out)
		return r.StatusCode, out
	}
	if code, out := grant(cliClient, "bob", "wrong"); code != 400 || out["error"] != "invalid_grant" {
		t.Errorf("wrong password: %d error=%v", code, out["error"])
	}
	if code, out := grant(cliClient, "mallory", password); code != 400 || out["error"] != "invalid_grant" {
		t.Errorf("unknown user: %d error=%v", code, out["error"])
	}
	if code, out := grant(webClient, "bob", password); code != 400 || out["error"] != "unauthorized_client" {
		t.Errorf("web client: %d error=%v", code, out["error"])
	}
	if code, out := grant("nobody", "bob", password); code != 401 || out["error"] != "invalid_client" {
		t.Errorf("unknown client: %d error=%v", code, out["error"])
	}
	code, out := grant(cliClient, "bob", password)
	at, _ := out["access_token"].(string)
	if code != 200 || at == "" || out["id_token"] != nil {
		t.Fatalf("password grant: %d error=%v id_token present=%v", code, out["error"], out["id_token"] != nil)
	}
	p, err := f.authenticator(t).Authenticate(context.Background(), at)
	if err != nil || p.LocalUser != "bob" {
		t.Fatalf("bob's token: %+v %v", p, err)
	}

	direct, err := f.idp.Token("alice")
	if err != nil {
		t.Fatal(err)
	}
	if p, err := f.authenticator(t).Authenticate(context.Background(), direct); err != nil || p.LocalUser != "alice" {
		t.Fatalf("Token(alice): %+v %v", p, err)
	}
	if _, err := f.idp.Token("mallory"); err == nil {
		t.Fatal("Token for a user not in the demo")
	}
}

func TestKeyPersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "key.json")
	a, err := LoadOrCreateKey(path)
	if err != nil {
		t.Fatal(err)
	}
	b, err := LoadOrCreateKey(path)
	if err != nil {
		t.Fatal(err)
	}
	if a.KeyID != b.KeyID || b.IsPublic() {
		t.Fatalf("reloaded key %q (public %v), want %q", b.KeyID, b.IsPublic(), a.KeyID)
	}
	if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("key file mode %v %v", st.Mode(), err)
	}
}
