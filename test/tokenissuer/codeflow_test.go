package tokenissuer_test

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/bbockelm/htcondor-iri/test/tokenissuer"
)

const (
	client   = "web"
	secret   = "s3cret"
	redirect = "http://localhost:1/login/callback"
	verifier = "a-verifier-of-enough-length-0123456789abcdef"
)

var noRedirect = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func challenge(v string) string {
	sum := sha256.Sum256([]byte(v))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func authzForm(mod func(url.Values)) url.Values {
	f := url.Values{
		"response_type": {"code"}, "client_id": {client}, "redirect_uri": {redirect},
		"scope": {"openid"}, "state": {"st"}, "nonce": {"nn"},
		"code_challenge": {challenge(verifier)}, "code_challenge_method": {"S256"},
		"subject": {"alice-sub"}, "decision": {"allow"},
	}
	if mod != nil {
		mod(f)
	}
	return f
}

// authorize posts the sign-in form and returns the redirect's query.
func authorize(t *testing.T, iss *tokenissuer.Server, mod func(url.Values)) url.Values {
	t.Helper()
	resp, err := noRedirect.PostForm(iss.URL()+tokenissuer.AuthorizePath, authzForm(mod))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("authorize: %s", resp.Status)
	}
	u, err := url.Parse(resp.Header.Get("Location"))
	if err != nil || !strings.HasPrefix(u.String(), redirect+"?") {
		t.Fatalf("authorize redirected to %q", resp.Header.Get("Location"))
	}
	if u.Query().Get("state") != "st" {
		t.Errorf("state not returned: %q", u.RawQuery)
	}
	return u.Query()
}

// redeem posts to the token endpoint with Basic client authentication.
func redeem(t *testing.T, iss *tokenissuer.Server, form url.Values, user, pass string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest("POST", iss.URL()+tokenissuer.TokenPath, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(user, pass)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func tokenForm(code string, mod func(url.Values)) url.Values {
	f := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {redirect}, "code_verifier": {verifier}}
	if mod != nil {
		mod(f)
	}
	return f
}

func TestCodeFlow(t *testing.T) {
	iss := tokenissuer.Start(t, tokenissuer.Options{}, false)
	iss.SetClientSecret(client, secret)

	// GET shows the form with no password field.
	q := authzForm(nil)
	q.Del("subject")
	q.Del("decision")
	resp, err := http.Get(iss.URL() + tokenissuer.AuthorizePath + "?" + q.Encode())
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(page), `id="subject"`) || strings.Contains(string(page), "password") {
		t.Fatalf("sign-in page: %s\n%s", resp.Status, page)
	}

	code := authorize(t, iss, nil).Get("code")
	status, out := redeem(t, iss, tokenForm(code, nil), client, secret)
	if status != http.StatusOK || out["id_token"] == "" || out["id_token"] == nil {
		t.Fatalf("redeem: %d %v", status, out)
	}
	// The code is single-use.
	if status, out := redeem(t, iss, tokenForm(code, nil), client, secret); status != http.StatusBadRequest || out["error"] != "invalid_grant" {
		t.Errorf("reused code: %d %v", status, out)
	}

	refused := []struct {
		name       string
		mod        func(url.Values)
		user, pass string
		status     int
		err        string
	}{
		{"wrong verifier", func(f url.Values) { f.Set("code_verifier", "another-verifier-of-enough-length-0123456789") }, client, secret, 400, "invalid_grant"},
		{"no verifier", func(f url.Values) { f.Del("code_verifier") }, client, secret, 400, "invalid_grant"},
		{"wrong redirect_uri", func(f url.Values) { f.Set("redirect_uri", "http://localhost:2/login/callback") }, client, secret, 400, "invalid_grant"},
		{"wrong secret", nil, client, "guess", 401, "invalid_client"},
		{"another client", nil, "other", "", 400, "invalid_grant"},
		{"wrong grant type", func(f url.Values) { f.Set("grant_type", "password") }, client, secret, 400, "unsupported_grant_type"},
		{"unknown code", func(f url.Values) { f.Set("code", "nope") }, client, secret, 400, "invalid_grant"},
	}
	for _, c := range refused {
		code := authorize(t, iss, nil).Get("code")
		status, out := redeem(t, iss, tokenForm(code, c.mod), c.user, c.pass)
		if status != c.status || out["error"] != c.err {
			t.Errorf("%s: %d %v, want %d %s", c.name, status, out, c.status, c.err)
		}
	}

	// Refusals at the authorization endpoint come back to the client.
	for name, c := range map[string]struct {
		mod  func(url.Values)
		want string
	}{
		"denied":     {func(f url.Values) { f.Set("decision", "deny") }, "access_denied"},
		"no openid":  {func(f url.Values) { f.Set("scope", "email") }, "invalid_scope"},
		"no PKCE":    {func(f url.Values) { f.Del("code_challenge") }, "invalid_request"},
		"plain PKCE": {func(f url.Values) { f.Set("code_challenge_method", "plain") }, "invalid_request"},
	} {
		q := authorize(t, iss, c.mod)
		if q.Get("error") != c.want || q.Get("code") != "" {
			t.Errorf("%s: %v, want error %s and no code", name, q, c.want)
		}
	}
}
