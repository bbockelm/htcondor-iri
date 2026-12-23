package webui

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/bbockelm/htcondor-iri/auth/htcapi"
	"github.com/bbockelm/htcondor-iri/auth/oidc"
	"github.com/bbockelm/htcondor-iri/grant"
	"github.com/bbockelm/htcondor-iri/identity"
	"github.com/bbockelm/htcondor-iri/principal"
)

// Login configures browser login, the authorization code flow with PKCE
// (S256), through one of:
//
//   - an oidc provider: the identity in the ID token is mapped to a local
//     account by the provider's own mapfile, links and mapping service,
//     as a bearer token from that issuer would be;
//   - an htcondor_api provider (Site): the code is redeemed for an access
//     token, htcondor-api's whoami names the site account, and the token
//     is revoked; with Grants, the grant is kept instead.
type Login struct {
	// Provider is the oidc IRI_AUTH_PROVIDERS entry browsers log in
	// through; nil with Site.
	Provider *oidc.Authenticator
	// Site is the htcondor_api provider browsers log in through; nil
	// with Provider.
	Site *htcapi.Provider
	// ProviderName is its configured name (reported as Principal.Provider).
	ProviderName string
	// ClientID and ClientSecret identify this server to the issuer. With
	// no secret the client is public and PKCE alone protects the code.
	ClientID     string
	ClientSecret string
	// Scopes requested; openid is required.
	Scopes []string
	// RedirectURL is the callback registered with the issuer
	// (<public URL>/login/callback).
	RedirectURL string
	// Grants, with Site, keeps the grant each login gives
	// (IRI_USER_CREDENTIALS = htcondor-api).
	Grants GrantKeeper
}

// GrantKeeper keeps the grant an htcondor-api login gave for a local
// account; grant.Credentials implements it.
type GrantKeeper interface {
	Login(ctx context.Context, user string, toks htcapi.Tokens) error
}

// Login flow limits.
const (
	// pendingLifetime is how long a user has to finish logging in at the
	// issuer.
	pendingLifetime = 10 * time.Minute
	// maxNext bounds the path a login returns to; a longer one is
	// replaced by the default.
	maxNext = 2048
	// maxTokenResponse bounds the token endpoint's answer.
	maxTokenResponse = 1 << 20
)

// Login error codes, passed to the home page as ?login_error=.
const (
	errLoginExpired     = "expired"     // no matching login in progress
	errLoginDenied      = "denied"      // the issuer refused or the user declined
	errLoginUnmapped    = "unmapped"    // the identity maps to no local account
	errLoginFailed      = "failed"      // the code exchange or the ID token failed
	errLoginUnavailable = "unavailable" // the issuer cannot be reached
	// The account's mapping or standing on the AP cannot be read.
	errLoginAccountUnavailable = "account_unavailable"
	errLoginSuspended          = "suspended" // the account is suspended
	// htcondor-api gave no grant the server can act with (no refresh
	// token, or an access token that is not an IDTOKEN).
	errLoginGrant = "grant"
)

// pending is a login sent to the issuer and not yet back. It travels in
// the browser's login cookie, sealed, so the server keeps nothing per
// login.
type pending struct {
	State    string `json:"s"`
	Nonce    string `json:"n"`
	Verifier string `json:"v"`
	Next     string `json:"x"`
	Expires  int64  `json:"e"` // Unix seconds
}

// sealer seals pending logins with AES-256-GCM under a key made at start:
// a login begun before a restart cannot be finished after it.
type sealer struct {
	aead cipher.AEAD
}

func newSealer() *sealer {
	key := make([]byte, 32)
	_, _ = rand.Read(key) // crypto/rand.Read never fails
	block, err := aes.NewCipher(key)
	if err != nil {
		panic(err) // a 32-byte key is always valid
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		panic(err)
	}
	return &sealer{aead: aead}
}

// seal returns p as a cookie value: base64url(nonce || ciphertext).
func (s *sealer) seal(p pending) string {
	plain, _ := json.Marshal(p)
	nonce := make([]byte, s.aead.NonceSize())
	_, _ = rand.Read(nonce)
	out := s.aead.Seal(nonce, nonce, plain, []byte(loginCookie))
	return base64.RawURLEncoding.EncodeToString(out)
}

// sealJSON returns v sealed as a cookie value, bound to the cookie's
// name.
func (s *sealer) sealJSON(name string, v any) string {
	plain, _ := json.Marshal(v)
	nonce := make([]byte, s.aead.NonceSize())
	_, _ = rand.Read(nonce)
	out := s.aead.Seal(nonce, nonce, plain, []byte(name))
	return base64.RawURLEncoding.EncodeToString(out)
}

// openJSON reads a value sealJSON sealed under name into v.
func (s *sealer) openJSON(name, value string, v any) bool {
	raw, err := base64.RawURLEncoding.DecodeString(value)
	ns := s.aead.NonceSize()
	if err != nil || len(raw) < ns+s.aead.Overhead() {
		return false
	}
	plain, err := s.aead.Open(nil, raw[:ns], raw[ns:], []byte(name))
	if err != nil {
		return false
	}
	return json.Unmarshal(plain, v) == nil
}

// open returns the pending login a cookie value holds, if it was sealed
// by this process and has not expired.
func (s *sealer) open(v string, now time.Time) (pending, bool) {
	raw, err := base64.RawURLEncoding.DecodeString(v)
	ns := s.aead.NonceSize()
	if err != nil || len(raw) < ns+s.aead.Overhead() {
		return pending{}, false
	}
	plain, err := s.aead.Open(nil, raw[:ns], raw[ns:], []byte(loginCookie))
	if err != nil {
		return pending{}, false
	}
	var p pending
	if json.Unmarshal(plain, &p) != nil || p.State == "" || now.Unix() >= p.Expires {
		return pending{}, false
	}
	return p, true
}

// endpoints are the login provider's authorization and token endpoints.
func (s *Server) endpoints(ctx context.Context) (authz, token string, err error) {
	if site := s.o.Login.Site; site != nil {
		m, err := site.Metadata(ctx)
		return m.AuthorizationEndpoint, m.TokenEndpoint, err
	}
	disc, err := s.o.Login.Provider.Discovery(ctx)
	if err == nil && (disc.AuthorizationEndpoint == "" || disc.TokenEndpoint == "") {
		err = errors.New("the discovery document has no code flow endpoints")
	}
	return disc.AuthorizationEndpoint, disc.TokenEndpoint, err
}

// loginClient is the HTTP client the login provider is reached with.
func (s *Server) loginClient() *http.Client {
	var c *http.Client
	if site := s.o.Login.Site; site != nil {
		c = site.HTTPClient()
	} else {
		c = s.o.Login.Provider.HTTPClient()
	}
	if c == nil {
		c = http.DefaultClient
	}
	return c
}

// authorizeURL is endpoint with the authorization request's parameters.
func authorizeURL(endpoint, clientID, redirect string, scopes []string, state, nonce, verifier string, extra url.Values) (string, error) {
	authz, err := url.Parse(endpoint)
	if err != nil || (authz.Scheme != "https" && authz.Scheme != "http") {
		return "", fmt.Errorf("bad authorization_endpoint %q", endpoint)
	}
	sum := sha256.Sum256([]byte(verifier))
	q := authz.Query()
	q.Set("response_type", "code")
	q.Set("client_id", clientID)
	q.Set("redirect_uri", redirect)
	q.Set("scope", strings.Join(scopes, " "))
	q.Set("state", state)
	if nonce != "" {
		q.Set("nonce", nonce)
	}
	q.Set("code_challenge", base64.RawURLEncoding.EncodeToString(sum[:]))
	q.Set("code_challenge_method", "S256")
	for k, vs := range extra {
		q[k] = vs
	}
	authz.RawQuery = q.Encode()
	return authz.String(), nil
}

// handleLogin starts a login: it records a state, a PKCE verifier and,
// for an OpenID provider, a nonce, binds the state to this browser with a
// short-lived cookie, and sends the browser to the issuer.
func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	authzEndpoint, _, err := s.endpoints(r.Context())
	if err != nil {
		s.log.WarnContext(r.Context(), "web login: the issuer's endpoints are unavailable", "error", err)
		s.loginError(w, r, errLoginUnavailable)
		return
	}
	state, verifier := randomToken(), randomToken()
	nonce := ""
	if s.o.Login.Site == nil {
		// htcondor-api issues no ID token, so it has no nonce to carry.
		nonce = randomToken()
	}
	target, err := authorizeURL(authzEndpoint, s.o.Login.ClientID, s.o.Login.RedirectURL, s.o.Login.Scopes, state, nonce, verifier, nil)
	if err != nil {
		s.log.WarnContext(r.Context(), "web login: "+err.Error())
		s.loginError(w, r, errLoginUnavailable)
		return
	}
	p := pending{
		State: state, Nonce: nonce, Verifier: verifier,
		Next:    localPath(r.URL.Query().Get("next")),
		Expires: s.now().Add(pendingLifetime).Unix(),
	}
	setCookie(w, loginCookie, s.sealer.seal(p), pendingLifetime)
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, target, http.StatusFound)
}

// handleCallback finishes a login: the state must be the one this
// browser's login cookie carries and must name a login in progress; the
// code is exchanged with the PKCE verifier; the login must name a local
// account (the ID token verified and mapped, or htcondor-api's whoami),
// one that is not reserved and is active in the account directory. Only
// then is a session created.
func (s *Server) handleCallback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	state := q.Get("state")
	c, err := r.Cookie(loginCookie)
	setCookie(w, loginCookie, "", 0)
	if err != nil || state == "" {
		s.loginError(w, r, errLoginExpired)
		return
	}
	p, ok := s.sealer.open(c.Value, s.now())
	if !ok || subtle.ConstantTimeCompare([]byte(p.State), []byte(state)) != 1 {
		s.loginError(w, r, errLoginExpired)
		return
	}
	if e := q.Get("error"); e != "" {
		s.log.InfoContext(r.Context(), "web login refused by the issuer", "error", e)
		s.loginError(w, r, errLoginDenied)
		return
	}
	code := q.Get("code")
	if code == "" {
		s.loginError(w, r, errLoginFailed)
		return
	}
	_, tokenEndpoint, err := s.endpoints(r.Context())
	if err != nil {
		s.log.WarnContext(r.Context(), "web login: the issuer's endpoints are unavailable", "error", err)
		s.loginError(w, r, errLoginUnavailable)
		return
	}
	tr, err := exchange(r.Context(), s.loginClient(), tokenEndpoint, s.o.Login.ClientID, s.o.Login.ClientSecret, s.o.Login.RedirectURL, code, p.Verifier)
	if err != nil {
		s.log.WarnContext(r.Context(), "web login: code exchange failed", "error", err)
		s.loginError(w, r, errLoginFailed)
		return
	}
	var pr principal.Principal
	var mapClaims map[string]any
	if s.o.Login.Site != nil {
		var code string
		pr, code = s.siteLogin(r.Context(), tr)
		if code != "" {
			s.loginError(w, r, code)
			return
		}
	} else {
		if tr.IDToken == "" {
			s.log.WarnContext(r.Context(), "web login: the token endpoint returned no id_token")
			s.loginError(w, r, errLoginFailed)
			return
		}
		pr, mapClaims, err = s.idTokens.VerifyLogin(r.Context(), tr.IDToken, p.Nonce)
		if err != nil {
			if errors.Is(err, oidc.ErrUnmapped) {
				// The identity is in err; an administrator adds it to the mapfile.
				s.log.InfoContext(r.Context(), "web login: identity not mapped", "error", err)
				s.loginError(w, r, errLoginUnmapped)
				return
			}
			if errors.Is(err, principal.ErrUnavailable) {
				s.log.WarnContext(r.Context(), "web login: the identity's mapping cannot be read", "error", err)
				s.loginError(w, r, errLoginAccountUnavailable)
				return
			}
			s.log.WarnContext(r.Context(), "web login: ID token refused", "error", err)
			s.loginError(w, r, errLoginFailed)
			return
		}
		pr.Provider = s.o.Login.ProviderName
	}
	if ref := s.o.Guard.Check(r.Context(), pr.LocalUser); ref != nil {
		s.log.InfoContext(r.Context(), "web login refused", "user", pr.LocalUser, "reason", ref.Code, "detail", ref.Detail)
		s.dropGrant(r.Context(), tr)
		if ref.Code == "suspended" {
			s.loginError(w, r, errLoginSuspended)
		} else {
			s.loginError(w, r, errLoginAccountUnavailable)
		}
		return
	}
	if code := s.keepGrant(r.Context(), pr.LocalUser, tr); code != "" {
		s.loginError(w, r, code)
		return
	}
	id, _ := s.sessions.create(pr, mapClaims)
	setCookie(w, sessionCookie, id, s.o.SessionLifetime)
	s.log.InfoContext(r.Context(), "web login", "user", pr.LocalUser, "provider", pr.Provider, "admin", s.isAdmin(pr.LocalUser))
	s.o.Metrics.Login("ok")
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, p.Next, http.StatusFound)
}

// revokeTimeout bounds the revocation of an htcondor-api login token.
const revokeTimeout = 5 * time.Second

// siteLogin asks htcondor-api who the access token's user is and checks
// the account name. Without Grants the token is revoked; with Grants it
// is kept for keepGrant, and revoked only when the login fails. It returns
// the session's principal, or a login error code.
func (s *Server) siteLogin(ctx context.Context, tr tokenResponse) (principal.Principal, string) {
	site := s.o.Login.Site
	if tr.AccessToken == "" {
		s.log.WarnContext(ctx, "web login: the token endpoint returned no access_token")
		return principal.Principal{}, errLoginFailed
	}
	user, err := site.Whoami(ctx, tr.AccessToken)
	if s.o.Login.Grants == nil {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), revokeTimeout)
		if rerr := site.Revoke(rctx, tr.AccessToken, s.o.Login.ClientID, s.o.Login.ClientSecret); rerr != nil {
			s.log.WarnContext(ctx, "web login: the htcondor-api login token could not be revoked", "error", rerr)
		}
		cancel()
	}
	code := ""
	switch {
	case errors.Is(err, htcapi.ErrNotAuthenticated), errors.Is(err, htcapi.ErrForeignDomain):
		s.log.InfoContext(ctx, "web login: htcondor-api names no account of this AP", "error", err)
		code = errLoginUnmapped
	case err != nil:
		s.log.WarnContext(ctx, "web login: htcondor-api's whoami failed", "error", err)
		code = errLoginUnavailable
	default:
		if rerr := s.reserved().CheckAccount(user); rerr != nil {
			s.log.InfoContext(ctx, "web login refused: the account may not log in", "user", user, "reason", rerr)
			code = errLoginUnmapped
		}
	}
	if code != "" {
		s.dropGrant(ctx, tr)
		return principal.Principal{}, code
	}
	return principal.Principal{LocalUser: user, Provider: s.o.Login.ProviderName, Issuer: site.Issuer(), Subject: user}, ""
}

// keepGrant keeps the grant of an htcondor-api login with Grants, and
// returns a login error code when it cannot.
func (s *Server) keepGrant(ctx context.Context, user string, tr tokenResponse) string {
	if s.o.Login.Site == nil || s.o.Login.Grants == nil {
		return ""
	}
	err := s.o.Login.Grants.Login(ctx, user, htcapi.Tokens{AccessToken: tr.AccessToken, RefreshToken: tr.RefreshToken, ExpiresIn: tr.ExpiresIn})
	if err == nil {
		return ""
	}
	s.dropGrant(ctx, tr)
	if errors.Is(err, grant.ErrNoRefreshToken) || errors.Is(err, grant.ErrNotIDToken) {
		s.log.ErrorContext(ctx, "web login: htcondor-api gave no grant the server can act with", "user", user, "error", err)
		return errLoginGrant
	}
	s.log.WarnContext(ctx, "web login: the grant cannot be kept now", "user", user, "error", err)
	return errLoginAccountUnavailable
}

// dropGrant revokes, with Grants, what an htcondor-api login that did not
// finish was given: the grant, through its refresh token, else the access
// token. Best effort.
func (s *Server) dropGrant(ctx context.Context, tr tokenResponse) {
	site := s.o.Login.Site
	if site == nil || s.o.Login.Grants == nil {
		return
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), revokeTimeout)
	defer cancel()
	var err error
	switch {
	case tr.RefreshToken != "":
		err = site.RevokeRefresh(rctx, tr.RefreshToken, s.o.Login.ClientID, s.o.Login.ClientSecret)
	case tr.AccessToken != "":
		err = site.Revoke(rctx, tr.AccessToken, s.o.Login.ClientID, s.o.Login.ClientSecret)
	}
	if err != nil {
		s.log.WarnContext(ctx, "web login: the htcondor-api grant of a refused login could not be revoked", "error", err)
	}
}

// reserved are the accounts no login may name.
func (s *Server) reserved() identity.Reserved {
	if s.o.Reserved != nil {
		return s.o.Reserved
	}
	return identity.Reserved{"root": true, "condor": true}
}

// tokenResponse is a token endpoint's answer.
type tokenResponse struct {
	IDToken      string `json:"id_token"`
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
	Error        string `json:"error"`
}

// exchange redeems code at the token endpoint. The caller keeps a refresh
// token in the answer only with Login.Grants.
func exchange(ctx context.Context, client *http.Client, endpoint, clientID, secret, redirect, code, verifier string) (tokenResponse, error) {
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {redirect},
		"code_verifier": {verifier},
	}
	if secret == "" {
		form.Set("client_id", clientID)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return tokenResponse{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if secret != "" {
		// client_secret_basic: each part form-encoded first (RFC 6749 2.3.1).
		req.SetBasicAuth(url.QueryEscape(clientID), url.QueryEscape(secret))
	}
	resp, err := client.Do(req)
	if err != nil {
		return tokenResponse{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxTokenResponse))
	if err != nil {
		return tokenResponse{}, err
	}
	var tr tokenResponse
	if err := json.Unmarshal(body, &tr); err != nil {
		return tokenResponse{}, fmt.Errorf("token endpoint answered %s with no JSON", resp.Status)
	}
	if resp.StatusCode != http.StatusOK {
		return tokenResponse{}, fmt.Errorf("token endpoint answered %s: %s", resp.Status, tr.Error)
	}
	if tr.IDToken == "" && tr.AccessToken == "" {
		return tokenResponse{}, errors.New("token endpoint returned no token")
	}
	return tr, nil
}

// handleLogout ends the session. It is a POST that must carry the
// session's CSRF token in X-CSRF-Token and, when the browser sends one,
// an Origin of this server.
func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.sessions.get(r)
	if !ok {
		setCookie(w, sessionCookie, "", 0)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if !s.csrfOK(r, sess) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "csrf"})
		return
	}
	s.sessions.remove(r)
	setCookie(w, sessionCookie, "", 0)
	w.WriteHeader(http.StatusNoContent)
}

// csrfHeader carries the session's CSRF token on state-changing requests.
const csrfHeader = "X-CSRF-Token"

// sameOrigin is false when the request says it comes from another site:
// an Origin that is not the public URL's, or Sec-Fetch-Site other than
// same-origin. A request with neither header (not from a browser) passes;
// the CSRF token is still required.
func (s *Server) sameOrigin(r *http.Request) bool {
	if o := r.Header.Get("Origin"); o != "" {
		u, err := url.Parse(o)
		if err != nil || origin(u) != s.origin {
			return false
		}
	}
	if sf := r.Header.Get("Sec-Fetch-Site"); sf != "" && sf != "same-origin" {
		return false
	}
	return true
}

// loginError sends the browser to the home page with an error code.
func (s *Server) loginError(w http.ResponseWriter, r *http.Request, code string) {
	s.o.Metrics.Login(code)
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, "/?login_error="+code, http.StatusFound)
}

// localPath returns p when it is a path on this server of at most maxNext
// bytes, else /activity. "//host" and "/\host" are refused: browsers
// treat both as another host.
func localPath(p string) string {
	const def = "/activity"
	if p == "" || len(p) > maxNext || !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") || strings.ContainsAny(p, "\\\r\n") {
		return def
	}
	u, err := url.Parse(p)
	if err != nil || u.Scheme != "" || u.Host != "" {
		return def
	}
	return p
}
