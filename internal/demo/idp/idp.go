// Package idp is the OpenID Connect provider of `htcondor-iri demo`: a
// fixed list of demo users who share one generated password, the
// authorization code flow with PKCE for browsers, the resource owner
// password grant for command-line clients, discovery and a JWKS.
//
// Only the demo command constructs it. No configuration knob reaches it,
// and it serves nothing unless a caller mounts Handler.
package idp

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

// Paths served by Handler, relative to the issuer URL.
const (
	DiscoveryPath = "/.well-known/openid-configuration"
	JWKSPath      = "/jwks"
	AuthorizePath = "/authorize"
	TokenPath     = "/token"
)

// alg is the signing algorithm of every token.
const alg = jose.ES256

// codeLifetime is how long an authorization code can be redeemed.
const codeLifetime = time.Minute

// maxCodes bounds the unredeemed codes; /authorize is unauthenticated
// until the password is checked, but codes are issued only after.
const maxCodes = 1000

// Client is a registered OAuth2 client. Every client is public: PKCE
// protects the code flow, and the password grant needs the demo password.
type Client struct {
	ID string
	// RedirectURIs are the exact redirect URIs the code flow accepts.
	// A client without any cannot use the code flow.
	RedirectURIs []string
	// Password allows the resource owner password grant.
	Password bool
}

// Options configures New.
type Options struct {
	// Issuer is the iss of every token and the base of every endpoint,
	// such as http://localhost:8743/idp.
	Issuer string
	// Users are the demo accounts. Each logs in with its name and Password.
	Users []string
	// Password is the one password of every demo user.
	Password string
	// Key signs every token: a private ES256 JWK (LoadOrCreateKey).
	Key jose.JSONWebKey
	// Audience is the aud of access tokens: the IRI server's public URL.
	Audience string
	// Clients are the registered clients.
	Clients []Client
	// TokenLifetime is the lifetime of access and ID tokens.
	TokenLifetime time.Duration
	// Now overrides the clock.
	Now func() time.Time
}

// IdP is the demo OpenID Connect provider. Its methods are safe for
// concurrent use.
type IdP struct {
	o      Options
	signer jose.Signer
	public jose.JSONWebKeySet

	mu    sync.Mutex
	codes map[string]grant
}

// grant is an issued, unredeemed authorization code.
type grant struct {
	clientID    string
	redirectURI string
	challenge   string
	nonce       string
	scope       string
	user        string
	expires     time.Time
}

// New returns the provider.
func New(o Options) (*IdP, error) {
	o.Issuer = strings.TrimRight(o.Issuer, "/")
	if o.Issuer == "" || o.Audience == "" || o.Password == "" || len(o.Users) == 0 {
		return nil, errors.New("idp: issuer, audience, password and users are required")
	}
	if o.Key.IsPublic() || o.Key.KeyID == "" {
		return nil, errors.New("idp: the key must be a private key with a kid")
	}
	if o.TokenLifetime <= 0 {
		o.TokenLifetime = 12 * time.Hour
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: alg, Key: o.Key},
		(&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", o.Key.KeyID))
	if err != nil {
		return nil, fmt.Errorf("idp: %w", err)
	}
	pub := o.Key.Public()
	pub.Use, pub.Algorithm = "sig", string(alg)
	return &IdP{o: o, signer: signer, public: jose.JSONWebKeySet{Keys: []jose.JSONWebKey{pub}}, codes: map[string]grant{}}, nil
}

// Subject is the sub claim of user's tokens. It differs from the account
// name, so that the server's mapfile, not the token, decides the account.
func Subject(user string) string { return "demo-user-" + user }

// MapfileLine is the line of an HTCondor mapfile (method SCITOKENS) that
// maps user's tokens from issuer to the account user.
func MapfileLine(issuer, user string) string {
	return fmt.Sprintf("SCITOKENS %q %s\n", strings.TrimRight(issuer, "/")+","+Subject(user), user)
}

// LoadOrCreateKey reads the private ES256 JWK in path, or generates one
// and writes it there (mode 0600) when the file does not exist.
func LoadOrCreateKey(path string) (jose.JSONWebKey, error) {
	var k jose.JSONWebKey
	b, err := os.ReadFile(path)
	switch {
	case err == nil:
		if err := k.UnmarshalJSON(b); err != nil {
			return k, fmt.Errorf("%s: %w", path, err)
		}
		if k.IsPublic() || k.KeyID == "" {
			return k, fmt.Errorf("%s: not a private key with a kid", path)
		}
		return k, nil
	case !errors.Is(err, os.ErrNotExist):
		return k, err
	}
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return k, err
	}
	k = jose.JSONWebKey{Key: priv, KeyID: randomHex(8), Algorithm: string(alg), Use: "sig"}
	b, err = k.MarshalJSON()
	if err != nil {
		return k, err
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		return k, err
	}
	return k, nil
}

// Handler serves the provider's endpoints at the paths above, relative to
// the issuer URL: mount it with http.StripPrefix of the issuer's path.
func (p *IdP) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+DiscoveryPath, p.discovery)
	mux.HandleFunc("GET "+JWKSPath, p.jwks)
	mux.HandleFunc(AuthorizePath, p.authorize)
	mux.HandleFunc("POST "+TokenPath, p.token)
	return mux
}

func (p *IdP) discovery(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                p.o.Issuer,
		"authorization_endpoint":                p.o.Issuer + AuthorizePath,
		"token_endpoint":                        p.o.Issuer + TokenPath,
		"jwks_uri":                              p.o.Issuer + JWKSPath,
		"response_types_supported":              []string{"code"},
		"grant_types_supported":                 []string{"authorization_code", "password"},
		"code_challenge_methods_supported":      []string{"S256"},
		"subject_types_supported":               []string{"public"},
		"id_token_signing_alg_values_supported": []string{string(alg)},
		"token_endpoint_auth_methods_supported": []string{"none"},
		"scopes_supported":                      []string{"openid", "profile", "email"},
		"claims_supported":                      []string{"iss", "sub", "aud", "exp", "iat", "nonce", "preferred_username", "name", "email"},
	})
}

func (p *IdP) jwks(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, p.public)
}

// The sign-in page. Every value is escaped by html/template.
var signInPage = template.Must(template.New("signin").Parse(`<!DOCTYPE html>
<html lang="en"><head><meta charset="utf-8"><title>htcondor-iri demo: sign in</title>
<style>body{font-family:system-ui,sans-serif;max-width:28rem;margin:3rem auto;padding:0 1rem}
label{display:block;margin:.4rem 0}button{margin-top:1rem;padding:.4rem 1.2rem}.err{color:#b00}</style></head>
<body>
<h1>htcondor-iri demo</h1>
<p>Sign in to <code>{{.ClientID}}</code> as one of the demo users. The password was printed when the demo started.</p>
{{if .Error}}<p class="err" id="error">{{.Error}}</p>{{end}}
<form method="post" action="{{.Action}}">
{{range $k, $v := .Hidden}}<input type="hidden" name="{{$k}}" value="{{$v}}">
{{end}}<fieldset><legend>User</legend>
{{range $i, $u := .Users}}<label><input type="radio" name="username" value="{{$u}}" id="user-{{$u}}"{{if eq $u $.Selected}} checked{{end}}> {{$u}}</label>
{{end}}</fieldset>
<label>Password <input type="password" name="password" id="password" autocomplete="current-password"></label>
<button type="submit" name="decision" value="allow" id="sign-in">Sign in</button>
<button type="submit" name="decision" value="deny" id="deny">Cancel</button>
</form>
</body></html>
`))

// authorize serves the authorization endpoint. GET shows the sign-in
// page; POST checks the user and password, issues a code and redirects
// to the client. The request must name a registered client and one of
// its redirect URIs, ask for the code response type with openid in its
// scope, and carry an S256 PKCE challenge.
func (p *IdP) authorize(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	q := r.Form
	client, ok := p.client(q.Get("client_id"))
	redirectURI := q.Get("redirect_uri")
	if !ok || !slices.Contains(client.RedirectURIs, redirectURI) {
		// Never redirect to an unregistered URI.
		http.Error(w, "unknown client_id or unregistered redirect_uri", http.StatusBadRequest)
		return
	}
	ru, err := url.Parse(redirectURI)
	if err != nil {
		http.Error(w, "bad redirect_uri", http.StatusBadRequest)
		return
	}
	back := func(params url.Values) {
		if s := q.Get("state"); s != "" {
			params.Set("state", s)
		}
		v := ru.Query()
		for k, vs := range params {
			v[k] = vs
		}
		u := *ru
		u.RawQuery = v.Encode()
		w.Header().Set("Cache-Control", "no-store")
		http.Redirect(w, r, u.String(), http.StatusFound)
	}
	switch {
	case q.Get("response_type") != "code":
		back(url.Values{"error": {"unsupported_response_type"}})
		return
	case !hasScope(q.Get("scope"), "openid"):
		back(url.Values{"error": {"invalid_scope"}, "error_description": {"the openid scope is required"}})
		return
	case q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "":
		back(url.Values{"error": {"invalid_request"}, "error_description": {"PKCE with S256 is required"}})
		return
	}
	if r.Method == http.MethodGet {
		p.signIn(w, q, "", http.StatusOK)
		return
	}
	if q.Get("decision") != "allow" {
		back(url.Values{"error": {"access_denied"}})
		return
	}
	user := q.Get("username")
	if !p.checkPassword(user, q.Get("password")) {
		p.signIn(w, q, "Unknown user or wrong password.", http.StatusUnauthorized)
		return
	}
	code := randomHex(24)
	g := grant{
		clientID: client.ID, redirectURI: redirectURI, challenge: q.Get("code_challenge"),
		nonce: q.Get("nonce"), scope: q.Get("scope"), user: user, expires: p.o.Now().Add(codeLifetime),
	}
	if !p.putCode(code, g) {
		http.Error(w, "too many sign-ins in progress; try again shortly", http.StatusServiceUnavailable)
		return
	}
	back(url.Values{"code": {code}})
}

func (p *IdP) signIn(w http.ResponseWriter, q url.Values, msg string, status int) {
	hidden := map[string]string{}
	for _, k := range []string{"response_type", "client_id", "redirect_uri", "scope", "state", "nonce", "code_challenge", "code_challenge_method"} {
		hidden[k] = q.Get(k)
	}
	selected := q.Get("username")
	if selected == "" {
		selected = q.Get("login_hint")
	}
	if selected == "" {
		selected = p.o.Users[0]
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'")
	w.WriteHeader(status)
	_ = signInPage.Execute(w, map[string]any{
		"ClientID": q.Get("client_id"), "Action": p.o.Issuer + AuthorizePath, "Hidden": hidden,
		"Users": p.o.Users, "Selected": selected, "Error": msg,
	})
}

// token serves the token endpoint: the authorization_code grant (with
// the PKCE verifier) and the password grant.
func (p *IdP) token(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		tokenError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	f := r.PostForm
	client, ok := p.client(f.Get("client_id"))
	if !ok {
		tokenError(w, http.StatusUnauthorized, "invalid_client", "unknown client_id")
		return
	}
	switch f.Get("grant_type") {
	case "authorization_code":
		g, ok := p.takeCode(f.Get("code"))
		switch {
		case !ok:
			tokenError(w, http.StatusBadRequest, "invalid_grant", "unknown, used or expired code")
		case g.clientID != client.ID || g.redirectURI != f.Get("redirect_uri"):
			tokenError(w, http.StatusBadRequest, "invalid_grant", "the code was issued to another client or redirect_uri")
		case !verifierMatches(f.Get("code_verifier"), g.challenge):
			tokenError(w, http.StatusBadRequest, "invalid_grant", "code_verifier does not match the code_challenge")
		default:
			p.issue(w, client.ID, g.user, g.scope, g.nonce, true)
		}
	case "password":
		user := f.Get("username")
		switch {
		case !client.Password:
			tokenError(w, http.StatusBadRequest, "unauthorized_client", "this client may not use the password grant")
		case !p.checkPassword(user, f.Get("password")):
			tokenError(w, http.StatusBadRequest, "invalid_grant", "unknown user or wrong password")
		default:
			p.issue(w, client.ID, user, f.Get("scope"), "", hasScope(f.Get("scope"), "openid"))
		}
	default:
		tokenError(w, http.StatusBadRequest, "unsupported_grant_type", "authorization_code and password are supported")
	}
}

// issue answers with an access token for user and, with idToken, an ID
// token for clientID.
func (p *IdP) issue(w http.ResponseWriter, clientID, user, scope, nonce string, idToken bool) {
	now := p.o.Now()
	exp := now.Add(p.o.TokenLifetime)
	common := map[string]any{
		"iss": p.o.Issuer, "sub": Subject(user), "iat": now.Unix(), "nbf": now.Unix(), "exp": exp.Unix(),
		"preferred_username": user,
	}
	at := map[string]any{"aud": p.o.Audience, "jti": randomHex(16), "client_id": clientID}
	if scope != "" {
		at["scope"] = scope
	}
	access, err := p.sign(common, at)
	if err != nil {
		tokenError(w, http.StatusInternalServerError, "server_error", err.Error())
		return
	}
	out := map[string]any{"access_token": access, "token_type": "Bearer", "expires_in": int(p.o.TokenLifetime.Seconds())}
	if scope != "" {
		out["scope"] = scope
	}
	if idToken {
		it := map[string]any{"aud": clientID, "auth_time": now.Unix(), "name": user, "email": user + "@localhost"}
		if nonce != "" {
			it["nonce"] = nonce
		}
		id, err := p.sign(common, it)
		if err != nil {
			tokenError(w, http.StatusInternalServerError, "server_error", err.Error())
			return
		}
		out["id_token"] = id
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, out)
}

// Token returns an access token for user directly, as the password grant
// would; the demo uses it for its own readiness checks and seeding.
func (p *IdP) Token(user string) (string, error) {
	if !slices.Contains(p.o.Users, user) {
		return "", fmt.Errorf("idp: %q is not a demo user", user)
	}
	now := p.o.Now()
	return p.sign(map[string]any{
		"iss": p.o.Issuer, "sub": Subject(user), "iat": now.Unix(), "nbf": now.Unix(),
		"exp": now.Add(p.o.TokenLifetime).Unix(), "preferred_username": user,
	}, map[string]any{"aud": p.o.Audience, "jti": randomHex(16), "client_id": "htcondor-iri-demo"})
}

func (p *IdP) sign(claims ...map[string]any) (string, error) {
	all := map[string]any{}
	for _, c := range claims {
		for k, v := range c {
			all[k] = v
		}
	}
	return jwt.Signed(p.signer).Claims(all).Serialize()
}

func (p *IdP) client(id string) (Client, bool) {
	for _, c := range p.o.Clients {
		if c.ID == id && id != "" {
			return c, true
		}
	}
	return Client{}, false
}

func (p *IdP) checkPassword(user, password string) bool {
	known := slices.Contains(p.o.Users, user)
	ok := subtle.ConstantTimeCompare([]byte(password), []byte(p.o.Password)) == 1
	return known && ok
}

func (p *IdP) putCode(code string, g grant) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.o.Now()
	for k, v := range p.codes {
		if now.After(v.expires) {
			delete(p.codes, k)
		}
	}
	if len(p.codes) >= maxCodes {
		return false
	}
	p.codes[code] = g
	return true
}

// takeCode removes and returns the grant for code, which is single-use.
func (p *IdP) takeCode(code string) (grant, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	g, ok := p.codes[code]
	delete(p.codes, code)
	if !ok || p.o.Now().After(g.expires) {
		return grant{}, false
	}
	return g, true
}

func verifierMatches(verifier, challenge string) bool {
	if verifier == "" {
		return false
	}
	sum := sha256.Sum256([]byte(verifier))
	return subtle.ConstantTimeCompare([]byte(base64.RawURLEncoding.EncodeToString(sum[:])), []byte(challenge)) == 1
}

func hasScope(scope, want string) bool {
	return slices.Contains(strings.Fields(scope), want)
}

func tokenError(w http.ResponseWriter, status int, code, desc string) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, status, map[string]string{"error": code, "error_description": desc})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// NewPassword returns a random password for the demo users.
func NewPassword() string {
	b := make([]byte, 9)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}
