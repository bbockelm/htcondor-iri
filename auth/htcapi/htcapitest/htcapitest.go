// Package htcapitest is a stand-in for htcondor-api's OAuth2 server, as
// the htcondor_api login provider uses it: the authorization server
// metadata, an authorization endpoint that approves at once (and, as
// htcondor-api does, refuses htcondor:identity with any scope but
// openid), the token
// endpoint (opaque access tokens, PKCE checked), whoami and revocation.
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
}

type grant struct{ user, challenge, redirect string }

// Start starts a fake htcondor-api.
func Start(t testing.TB, clientID, secret string) *Server {
	t.Helper()
	s := &Server{ClientID: clientID, Secret: secret, codes: map[string]grant{}, tokens: map[string]string{}}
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
		s.codes[code] = grant{user: s.user, challenge: q.Get("code_challenge"), redirect: q.Get("redirect_uri")}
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
	g, ok := s.codes[r.PostForm.Get("code")]
	delete(s.codes, r.PostForm.Get("code"))
	sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
	if !ok || base64.RawURLEncoding.EncodeToString(sum[:]) != g.challenge || r.PostForm.Get("redirect_uri") != g.redirect {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_grant"})
		return
	}
	tok := "opaque-" + random()
	s.tokens[tok] = g.user
	out := map[string]any{"access_token": tok, "token_type": "bearer", "expires_in": 3600}
	if s.refresh {
		out["refresh_token"] = "refresh-" + random()
	}
	_ = json.NewEncoder(w).Encode(out)
}

func (s *Server) revoke(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil || !s.clientOK(r) {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	s.mu.Lock()
	tok := r.PostForm.Get("token")
	delete(s.tokens, tok)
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
