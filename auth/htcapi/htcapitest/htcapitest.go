// Package htcapitest is a stand-in for htcondor-api's OAuth2 server, as
// the htcondor_api login provider uses it: the authorization server
// metadata, an authorization endpoint that approves at once (and, as
// htcondor-api does, refuses htcondor:identity with any scope but
// openid), the token endpoint (PKCE checked; opaque access tokens, or
// IDTOKEN-shaped ones for a grant holding htcondor:idtoken; refresh
// tokens that rotate, a reused one ending the whole grant), whoami and
// revocation (a revoked refresh token ends its grant).
package htcapitest

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
)

// Server is a fake htcondor-api.
type Server struct {
	*httptest.Server
	ClientID, Secret string

	mu sync.Mutex
	// User is the account the next login signs in as; "" makes whoami
	// answer authenticated false.
	user string
	// Deny makes the authorization endpoint answer access_denied.
	deny   bool
	codes  map[string]grant
	tokens map[string]string // access token -> user
	// Revoked are the revoked tokens; Whoamis counts whoami calls; Scopes
	// are the scopes of each authorization request.
	revoked []string
	whoamis int
	scopes  []string
	// RefreshToken adds a refresh token to the token answers.
	refresh bool

	// The grants, by id; refresh tokens current and rotated away.
	grants    map[int]*fakeGrant
	nextGrant int
	current   map[string]int // refresh token -> grant
	used      map[string]int // rotated-away refresh token -> grant
	refreshes int
	expiresIn int64
	// refreshErr and refreshStatus make the refresh grant fail.
	refreshErr    string
	refreshStatus int
}

type grant struct {
	user, challenge, redirect string
	scopes                    []string
}

// fakeGrant is one consent: its access tokens and current refresh token.
type fakeGrant struct {
	user    string
	scopes  []string
	live    bool
	refresh string
	access  []string
}

// Start starts a fake htcondor-api.
func Start(t testing.TB, clientID, secret string) *Server {
	t.Helper()
	s := &Server{ClientID: clientID, Secret: secret, codes: map[string]grant{}, tokens: map[string]string{},
		grants: map[int]*fakeGrant{}, current: map[string]int{}, used: map[string]int{}, expiresIn: 3600}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", s.metadata)
	mux.HandleFunc("GET /oauth2/authorize", s.authorize)
	mux.HandleFunc("POST /oauth2/token", s.token)
	mux.HandleFunc("POST /oauth2/revoke", s.revoke)
	mux.HandleFunc("GET /api/v1/whoami", s.whoami)
	s.Server = httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return s
}

// SetUser sets the account the next login signs in as.
func (s *Server) SetUser(u string) { s.mu.Lock(); s.user = u; s.mu.Unlock() }

// SetDeny makes the authorization endpoint deny.
func (s *Server) SetDeny(d bool) { s.mu.Lock(); s.deny = d; s.mu.Unlock() }

// SetRefresh makes the token endpoint return a refresh token too.
func (s *Server) SetRefresh(r bool) { s.mu.Lock(); s.refresh = r; s.mu.Unlock() }

// SetExpiresIn sets the access tokens' expires_in.
func (s *Server) SetExpiresIn(secs int64) { s.mu.Lock(); s.expiresIn = secs; s.mu.Unlock() }

// SetRefreshError makes the refresh grant answer 400 with the OAuth2
// error code; "" restores it.
func (s *Server) SetRefreshError(code string) { s.mu.Lock(); s.refreshErr = code; s.mu.Unlock() }

// SetRefreshStatus makes the refresh grant answer with the HTTP status
// and no OAuth2 error (a proxy in the way); 0 restores it.
func (s *Server) SetRefreshStatus(status int) { s.mu.Lock(); s.refreshStatus = status; s.mu.Unlock() }

// Refreshes counts the refresh grants answered with tokens.
func (s *Server) Refreshes() int { s.mu.Lock(); defer s.mu.Unlock(); return s.refreshes }

// LiveGrants counts user's grants that have not ended.
func (s *Server) LiveGrants(user string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, g := range s.grants {
		if g.live && g.user == user {
			n++
		}
	}
	return n
}

// Revoked returns the revoked tokens.
func (s *Server) Revoked() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.revoked...)
}

// Live returns the access tokens issued and not revoked.
func (s *Server) Live() int { s.mu.Lock(); defer s.mu.Unlock(); return len(s.tokens) }

// Whoamis counts whoami calls.
func (s *Server) Whoamis() int { s.mu.Lock(); defer s.mu.Unlock(); return s.whoamis }

// Scopes are the scope parameters of the authorization requests.
func (s *Server) Scopes() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.scopes...)
}

func (s *Server) metadata(w http.ResponseWriter, _ *http.Request) {
	_ = json.NewEncoder(w).Encode(map[string]string{
		"issuer": s.URL, "authorization_endpoint": s.URL + "/oauth2/authorize",
		"token_endpoint": s.URL + "/oauth2/token", "revocation_endpoint": s.URL + "/oauth2/revoke",
	})
}

func random() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (s *Server) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Get("client_id") != s.ClientID || q.Get("code_challenge_method") != "S256" || q.Get("response_type") != "code" {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	back, err := url.Parse(q.Get("redirect_uri"))
	if err != nil {
		http.Error(w, "bad redirect", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	s.scopes = append(s.scopes, q.Get("scope"))
	v := url.Values{"state": {q.Get("state")}}
	switch {
	case identityMix(strings.Fields(q.Get("scope"))):
		v.Set("error", "invalid_scope")
	case s.deny:
		v.Set("error", "access_denied")
	default:
		code := random()
		s.codes[code] = grant{user: s.user, challenge: q.Get("code_challenge"), redirect: q.Get("redirect_uri"), scopes: strings.Fields(q.Get("scope"))}
		v.Set("code", code)
	}
	s.mu.Unlock()
	back.RawQuery = v.Encode()
	http.Redirect(w, r, back.String(), http.StatusFound)
}

// identityMix reports a request for htcondor:identity with any scope but
// openid, which htcondor-api refuses at authorization.
func identityMix(scopes []string) bool {
	if !slices.Contains(scopes, "htcondor:identity") {
		return false
	}
	for _, sc := range scopes {
		if sc != "htcondor:identity" && sc != "openid" {
			return true
		}
	}
	return false
}

func (s *Server) clientOK(r *http.Request) bool {
	id, secret, ok := r.BasicAuth()
	if !ok {
		return false
	}
	id, _ = url.QueryUnescape(id)
	secret, _ = url.QueryUnescape(secret)
	return id == s.ClientID && secret == s.Secret
}

func (s *Server) token(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil || !s.clientOK(r) {
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_client"})
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.PostForm.Get("grant_type") == "refresh_token" {
		s.refreshGrant(w, r.PostForm.Get("refresh_token"))
		return
	}
	g, ok := s.codes[r.PostForm.Get("code")]
	delete(s.codes, r.PostForm.Get("code"))
	sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
	if !ok || base64.RawURLEncoding.EncodeToString(sum[:]) != g.challenge || r.PostForm.Get("redirect_uri") != g.redirect {
		oauthError(w, "invalid_grant")
		return
	}
	s.nextGrant++
	fg := &fakeGrant{user: g.user, scopes: g.scopes, live: true}
	s.grants[s.nextGrant] = fg
	out := map[string]any{"access_token": s.issueAccess(fg), "token_type": "bearer", "expires_in": s.expiresIn}
	if s.refresh || slices.Contains(g.scopes, "offline_access") {
		fg.refresh = "refresh-" + random()
		s.current[fg.refresh] = s.nextGrant
		out["refresh_token"] = fg.refresh
	}
	_ = json.NewEncoder(w).Encode(out)
}

// issueAccess issues an access token for g: IDTOKEN-shaped when the grant
// holds htcondor:idtoken.
func (s *Server) issueAccess(g *fakeGrant) string {
	tok := "opaque-" + random()
	if slices.Contains(g.scopes, "htcondor:idtoken") {
		h, _ := json.Marshal(map[string]string{"alg": "HS256", "typ": "JWT", "kid": "POOL"})
		c, _ := json.Marshal(map[string]any{"sub": g.user + "@example.org", "jti": random(), "scope": strings.Join(g.scopes, " ")})
		tok = base64.RawURLEncoding.EncodeToString(h) + "." + base64.RawURLEncoding.EncodeToString(c) + "." + random()
	}
	s.tokens[tok] = g.user
	g.access = append(g.access, tok)
	return tok
}

func oauthError(w http.ResponseWriter, code string) {
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": code})
}

// refreshGrant answers grant_type=refresh_token as fosite does: the
// refresh token rotates, and one used again ends its grant.
func (s *Server) refreshGrant(w http.ResponseWriter, refresh string) {
	if s.refreshStatus != 0 {
		w.WriteHeader(s.refreshStatus)
		return
	}
	if s.refreshErr != "" {
		oauthError(w, s.refreshErr)
		return
	}
	if id, ok := s.used[refresh]; ok {
		s.end(id)
		oauthError(w, "invalid_grant")
		return
	}
	id, ok := s.current[refresh]
	g := s.grants[id]
	if !ok || g == nil || !g.live {
		oauthError(w, "invalid_grant")
		return
	}
	delete(s.current, refresh)
	s.used[refresh] = id
	for _, a := range g.access {
		delete(s.tokens, a)
	}
	g.access = nil
	g.refresh = "refresh-" + random()
	s.current[g.refresh] = id
	s.refreshes++
	_ = json.NewEncoder(w).Encode(map[string]any{
		"access_token": s.issueAccess(g), "refresh_token": g.refresh, "token_type": "bearer", "expires_in": s.expiresIn,
	})
}

// end ends grant id: its tokens no longer work.
func (s *Server) end(id int) {
	g := s.grants[id]
	if g == nil {
		return
	}
	g.live = false
	delete(s.current, g.refresh)
	for _, a := range g.access {
		delete(s.tokens, a)
	}
	g.access = nil
}

func (s *Server) revoke(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil || !s.clientOK(r) {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	s.mu.Lock()
	tok := r.PostForm.Get("token")
	delete(s.tokens, tok)
	if id, ok := s.current[tok]; ok {
		s.end(id)
	}
	s.revoked = append(s.revoked, tok)
	s.mu.Unlock()
	w.WriteHeader(http.StatusOK)
}

func (s *Server) whoami(w http.ResponseWriter, r *http.Request) {
	tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	s.mu.Lock()
	s.whoamis++
	user, ok := s.tokens[tok]
	s.mu.Unlock()
	if !ok || user == "" {
		_ = json.NewEncoder(w).Encode(map[string]any{"authenticated": false})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"authenticated": true, "user": user})
}

// Grant makes a grant for user with scopes, as a consent and code
// exchange would, and returns its access and refresh tokens.
func (s *Server) Grant(user string, scopes ...string) (access, refresh string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextGrant++
	g := &fakeGrant{user: user, scopes: scopes, live: true, refresh: "refresh-" + random()}
	s.grants[s.nextGrant] = g
	s.current[g.refresh] = s.nextGrant
	return s.issueAccess(g), g.refresh
}
