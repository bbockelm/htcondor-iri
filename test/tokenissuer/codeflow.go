package tokenissuer

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"html/template"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Paths of the authorization code flow.
const (
	AuthorizePath = "/authorize"
	TokenPath     = "/token"
)

// codeLifetime is how long an authorization code can be redeemed.
const codeLifetime = time.Minute

// grant is an issued, unredeemed authorization code.
type grant struct {
	clientID    string
	redirectURI string
	challenge   string
	nonce       string
	subject     string
	expires     time.Time
	// authTime is when the user signed in (the ID token's auth_time).
	authTime time.Time
}

// SetClientSecret makes the token endpoint require secret (HTTP Basic or
// client_secret in the form) from clientID. A client with no secret
// registered is a public client: PKCE alone.
func (i *Issuer) SetClientSecret(clientID, secret string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.secrets == nil {
		i.secrets = map[string]string{}
	}
	i.secrets[clientID] = secret
}

// SetSubjectClaims adds claims to the ID tokens issued for subject (an
// email, for a mapping service keyed on it).
func (i *Issuer) SetSubjectClaims(subject string, claims map[string]any) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.subjectClaims == nil {
		i.subjectClaims = map[string]map[string]any{}
	}
	i.subjectClaims[subject] = claims
}

// The sign-in page. Every value is escaped by html/template.
var signInPage = template.Must(template.New("signin").Parse(`<!DOCTYPE html>
<html><head><meta charset="utf-8"><title>Test issuer sign-in</title></head>
<body>
<h1>Test issuer</h1>
<p>Client <code>{{.ClientID}}</code> asks you to sign in.</p>
<form method="post" action="{{.Action}}">
{{range $k, $v := .Hidden}}<input type="hidden" name="{{$k}}" value="{{$v}}">
{{end}}<label>Subject <input name="subject" id="subject" value="{{.Hint}}" autocomplete="off"></label>
<button type="submit" name="decision" value="allow" id="allow">Sign in</button>
<button type="submit" name="decision" value="deny" id="deny">Deny</button>
</form>
</body></html>
`))

// authorize serves the authorization endpoint: GET shows a sign-in form
// that asks only for the subject to put in the ID token (no password),
// POST issues a code and redirects to the client. The request must be a
// code request with openid in its scope and an S256 PKCE challenge.
func (i *Issuer) authorize(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	q := r.Form
	clientID, redirectURI := q.Get("client_id"), q.Get("redirect_uri")
	ru, err := url.Parse(redirectURI)
	if clientID == "" || err != nil || (ru.Scheme != "http" && ru.Scheme != "https") || ru.Host == "" {
		http.Error(w, "client_id and an absolute redirect_uri are required", http.StatusBadRequest)
		return
	}
	back := func(params url.Values) {
		params.Set("state", q.Get("state"))
		ru.RawQuery = params.Encode()
		http.Redirect(w, r, ru.String(), http.StatusFound)
	}
	switch {
	case q.Get("response_type") != "code":
		back(url.Values{"error": {"unsupported_response_type"}})
		return
	case !hasScope(q.Get("scope"), "openid"):
		back(url.Values{"error": {"invalid_scope"}})
		return
	case q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "":
		back(url.Values{"error": {"invalid_request"}, "error_description": {"PKCE with S256 is required"}})
		return
	}
	if r.Method == http.MethodGet {
		hidden := map[string]string{}
		for _, k := range []string{"response_type", "client_id", "redirect_uri", "scope", "state", "nonce", "code_challenge", "code_challenge_method"} {
			hidden[k] = q.Get(k)
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = signInPage.Execute(w, map[string]any{
			"ClientID": clientID, "Action": AuthorizePath, "Hidden": hidden, "Hint": q.Get("login_hint"),
		})
		return
	}
	if q.Get("decision") != "allow" {
		back(url.Values{"error": {"access_denied"}})
		return
	}
	sub := strings.TrimSpace(q.Get("subject"))
	if sub == "" {
		back(url.Values{"error": {"access_denied"}, "error_description": {"no subject"}})
		return
	}
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	code := hex.EncodeToString(b)
	i.mu.Lock()
	if i.grants == nil {
		i.grants = map[string]grant{}
	}
	i.grants[code] = grant{
		clientID: clientID, redirectURI: redirectURI, challenge: q.Get("code_challenge"),
		nonce: q.Get("nonce"), subject: sub, expires: i.clock().Add(codeLifetime), authTime: i.clock(),
	}
	i.mu.Unlock()
	back(url.Values{"code": {code}})
}

// token serves the token endpoint for the authorization_code grant: the
// code is redeemed once, by the client it was issued to, with the same
// redirect_uri and a code_verifier matching the challenge. The answer
// carries an ID token (aud = the client id, with the login's nonce and
// auth_time, the time of the sign-in) and
// an access token of the same shape as the ID token.
func (i *Issuer) token(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		tokenError(w, "invalid_request", http.StatusBadRequest)
		return
	}
	f := r.PostForm
	if f.Get("grant_type") != "authorization_code" {
		tokenError(w, "unsupported_grant_type", http.StatusBadRequest)
		return
	}
	clientID, secret, basic := r.BasicAuth()
	if basic {
		// RFC 6749 section 2.3.1: form-encoded before Basic encoding.
		clientID, _ = url.QueryUnescape(clientID)
		secret, _ = url.QueryUnescape(secret)
	} else {
		clientID, secret = f.Get("client_id"), f.Get("client_secret")
	}
	code := f.Get("code")
	i.mu.Lock()
	g, ok := i.grants[code]
	delete(i.grants, code)
	want, confidential := i.secrets[clientID]
	now := i.clock()
	i.mu.Unlock()
	if confidential && subtle.ConstantTimeCompare([]byte(secret), []byte(want)) != 1 {
		tokenError(w, "invalid_client", http.StatusUnauthorized)
		return
	}
	sum := sha256.Sum256([]byte(f.Get("code_verifier")))
	verifier := base64.RawURLEncoding.EncodeToString(sum[:])
	if !ok || now.After(g.expires) || g.clientID != clientID || g.redirectURI != f.Get("redirect_uri") ||
		subtle.ConstantTimeCompare([]byte(verifier), []byte(g.challenge)) != 1 {
		tokenError(w, "invalid_grant", http.StatusBadRequest)
		return
	}
	extra := map[string]any{"azp": clientID, "auth_time": g.authTime.Unix()}
	i.mu.Lock()
	for k, v := range i.subjectClaims[g.subject] {
		extra[k] = v
	}
	i.mu.Unlock()
	if g.nonce != "" {
		extra["nonce"] = g.nonce
	}
	idTok, err := i.Mint(Token{Subject: g.subject, Audience: []string{clientID}, Extra: extra})
	if err != nil {
		tokenError(w, "server_error", http.StatusInternalServerError)
		return
	}
	access, err := i.Mint(Token{Subject: g.subject, Audience: []string{clientID}})
	if err != nil {
		tokenError(w, "server_error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, map[string]any{
		"access_token": access, "token_type": "Bearer", "expires_in": 600, "id_token": idTok,
	})
}

func tokenError(w http.ResponseWriter, code string, status int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(`{"error":"` + code + `"}`))
}

func hasScope(scope, want string) bool {
	for _, s := range strings.Fields(scope) {
		if s == want {
			return true
		}
	}
	return false
}
