package webui

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/bbockelm/htcondor-iri/auth/mapcallout"
	"github.com/bbockelm/htcondor-iri/auth/oidc"
)

// emailService maps by the email claim only, and records the claims each
// request carried.
type emailService struct {
	mu    sync.Mutex
	users map[string]string // email -> account
	seen  []map[string]any
}

func (s *emailService) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Claims map[string]any `json:"claims"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		s.mu.Lock()
		s.seen = append(s.seen, req.Claims)
		email, _ := req.Claims["email"].(string)
		u, ok := s.users[email]
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if !ok {
			_, _ = w.Write([]byte(`{"user":null}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"user": u})
	})
}

// TestRemapSendsTheLoginsMappingClaims: a deployment whose mapping
// service is keyed on email keeps its web sessions through token mints
// and a restart: the login's MAPPING_CLAIMS are kept and sent again.
func TestRemapSendsTheLoginsMappingClaims(t *testing.T) {
	svc := &emailService{users: map[string]string{"alice@example.edu": "alice"}}
	srv := httptest.NewTLSServer(svc.handler())
	t.Cleanup(srv.Close)
	e := newEnv(t, func(o *Options) {
		co, err := mapcallout.New(mapcallout.Config{Provider: "stub", URL: srv.URL + "/map", Claims: []string{"email"}, HTTPClient: srv.Client(), CacheTTL: -1, NegativeCacheTTL: -1})
		if err != nil {
			t.Fatal(err)
		}
		prov, err := oidc.New(oidc.Config{Name: "stub", Issuer: o.Login.Provider.Issuer(), Audiences: []string{"https://iri.test"}, Callout: co, HTTPClient: o.Login.Provider.HTTPClient()})
		if err != nil {
			t.Fatal(err)
		}
		o.Login.Provider = prov
	})
	e.iss.SetSubjectClaims("email-user", map[string]any{"email": "alice@example.edu", "name": "Alice"})
	b := e.browser()
	if got := b.login("email-user", ""); got != "/activity" {
		t.Fatalf("login: %q", got)
	}
	if s := b.session(); !s.LoggedIn || s.User != "alice" {
		t.Fatalf("session %+v", s)
	}
	for i := range 3 {
		if code, out := b.post("/web/api/token", nil, b.csrf()); code != http.StatusOK {
			t.Fatalf("mint %d: %d %v", i, code, out)
		}
	}
	e.restart()
	if code, out := b.post("/web/api/token", nil, b.csrf()); code != http.StatusOK {
		t.Fatalf("mint after a restart: %d %v", code, out)
	}
	svc.mu.Lock()
	defer svc.mu.Unlock()
	if len(svc.seen) < 5 {
		t.Fatalf("%d requests to the mapping service", len(svc.seen))
	}
	for i, c := range svc.seen {
		if c["email"] != "alice@example.edu" {
			t.Errorf("request %d carried %v", i, c)
		}
		if _, ok := c["name"]; ok {
			t.Errorf("request %d carried a claim MAPPING_CLAIMS does not list: %v", i, c)
		}
	}
	// The address no longer maps: the next mint ends the session.
	svc.users = map[string]string{}
	svc.mu.Unlock()
	code, _ := b.post("/web/api/token", nil, b.csrf())
	svc.mu.Lock()
	if code != http.StatusUnauthorized {
		t.Errorf("mint after the mapping was withdrawn: %d", code)
	}
}
