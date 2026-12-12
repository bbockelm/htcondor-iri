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

	"github.com/bbockelm/htcondor-iri/auth/oidc"
)

// Login configures browser login: the OpenID Connect authorization code
// flow with PKCE (S256) against one oidc provider. The identity in the ID
// token is mapped to a local account by the provider's own mapfile, as a
// bearer token from that issuer would be.
type Login struct {
	// Provider is the IRI_AUTH_PROVIDERS entry browsers log in through.
	Provider *oidc.Authenticator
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

// handleLogin starts a login: it records a state, nonce and PKCE verifier,
// binds the state to this browser with a short-lived cookie, and sends
// the browser to the issuer.
func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	disc, err := s.o.Login.Provider.Discovery(r.Context())
	if err != nil || disc.AuthorizationEndpoint == "" || disc.TokenEndpoint == "" {
		s.log.WarnContext(r.Context(), "web login: the issuer's discovery document is unavailable or has no code flow endpoints", "error", err)
		s.loginError(w, r, errLoginUnavailable)
		return
	}
	authz, err := url.Parse(disc.AuthorizationEndpoint)
	if err != nil || (authz.Scheme != "https" && authz.Scheme != "http") {
		s.log.WarnContext(r.Context(), "web login: bad authorization_endpoint", "endpoint", disc.AuthorizationEndpoint)
		s.loginError(w, r, errLoginUnavailable)
		return
	}
	state, nonce, verifier := randomToken(), randomToken(), randomToken()
	p := pending{
		State: state, Nonce: nonce, Verifier: verifier,
		Next:    localPath(r.URL.Query().Get("next")),
		Expires: s.now().Add(pendingLifetime).Unix(),
	}
	setCookie(w, loginCookie, s.sealer.seal(p), pendingLifetime)
	sum := sha256.Sum256([]byte(verifier))
	q := authz.Query()
	q.Set("response_type", "code")
	q.Set("client_id", s.o.Login.ClientID)
	q.Set("redirect_uri", s.o.Login.RedirectURL)
	q.Set("scope", strings.Join(s.o.Login.Scopes, " "))
	q.Set("state", state)
	q.Set("nonce", nonce)
	q.Set("code_challenge", base64.RawURLEncoding.EncodeToString(sum[:]))
	q.Set("code_challenge_method", "S256")
	authz.RawQuery = q.Encode()
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, authz.String(), http.StatusFound)
}

// handleCallback finishes a login: the state must be the one this
// browser's login cookie carries and must name a login in progress; the
// code is exchanged with the PKCE verifier; the ID token must verify with
// this client as its audience and carry the login's nonce, and its
// identity must map to a local account. Only then is a session created.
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
	idToken, err := s.exchange(r.Context(), code, p.Verifier)
	if err != nil {
		s.log.WarnContext(r.Context(), "web login: code exchange failed", "error", err)
		s.loginError(w, r, errLoginFailed)
		return
	}
	pr, err := s.idTokens.Verify(r.Context(), idToken, p.Nonce)
	if err != nil {
		if errors.Is(err, oidc.ErrUnmapped) {
			// The identity is in err; an administrator adds it to the mapfile.
			s.log.InfoContext(r.Context(), "web login: identity not mapped", "error", err)
			s.loginError(w, r, errLoginUnmapped)
			return
		}
		s.log.WarnContext(r.Context(), "web login: ID token refused", "error", err)
		s.loginError(w, r, errLoginFailed)
		return
	}
	pr.Provider = s.o.Login.ProviderName
	id, _ := s.sessions.create(pr)
	setCookie(w, sessionCookie, id, s.o.SessionLifetime)
	s.log.InfoContext(r.Context(), "web login", "user", pr.LocalUser, "provider", pr.Provider, "admin", s.isAdmin(pr.LocalUser))
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, p.Next, http.StatusFound)
}

// exchange redeems code at the token endpoint and returns the ID token.
func (s *Server) exchange(ctx context.Context, code, verifier string) (string, error) {
	disc, err := s.o.Login.Provider.Discovery(ctx)
	if err != nil {
		return "", err
	}
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {s.o.Login.RedirectURL},
		"code_verifier": {verifier},
	}
	if s.o.Login.ClientSecret == "" {
		form.Set("client_id", s.o.Login.ClientID)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, disc.TokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if s.o.Login.ClientSecret != "" {
		// client_secret_basic: each part form-encoded first (RFC 6749 2.3.1).
		req.SetBasicAuth(url.QueryEscape(s.o.Login.ClientID), url.QueryEscape(s.o.Login.ClientSecret))
	}
	client := s.o.Login.Provider.HTTPClient()
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxTokenResponse))
	if err != nil {
		return "", err
	}
	var tr struct {
		IDToken string `json:"id_token"`
		Error   string `json:"error"`
	}
	if err := json.Unmarshal(body, &tr); err != nil {
		return "", fmt.Errorf("token endpoint answered %s with no JSON", resp.Status)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("token endpoint answered %s: %s", resp.Status, tr.Error)
	}
	if tr.IDToken == "" {
		return "", errors.New("token endpoint returned no id_token")
	}
	return tr.IDToken, nil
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
	if !s.sameOrigin(r) || subtle.ConstantTimeCompare([]byte(r.Header.Get(csrfHeader)), []byte(sess.csrf)) != 1 {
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
