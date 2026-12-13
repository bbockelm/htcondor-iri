package main

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/bbockelm/htcondor-iri/auth"
	"github.com/bbockelm/htcondor-iri/auth/oidc"
	"github.com/bbockelm/htcondor-iri/webui"
)

func TestCheckLoginEndpoints(t *testing.T) {
	var doc map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(doc)
	}))
	defer srv.Close()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	login := func() webui.Login {
		p, err := oidc.New(oidc.Config{Name: "p", Issuer: srv.URL, Audiences: []string{"a"}, Mapfile: "/dev/null", HTTPClient: srv.Client()})
		if err != nil {
			t.Fatal(err)
		}
		return webui.Login{Provider: p, ProviderName: "p"}
	}
	doc = map[string]any{"issuer": srv.URL, "jwks_uri": srv.URL + "/jwks"}
	if err := checkLoginEndpoints(login(), log); err == nil {
		t.Error("a discovery document without the code flow's endpoints was accepted")
	}
	doc["authorization_endpoint"] = srv.URL + "/authorize"
	doc["token_endpoint"] = srv.URL + "/token"
	if err := checkLoginEndpoints(login(), log); err != nil {
		t.Errorf("complete discovery document: %v", err)
	}
	srv.Close() // unreachable now: logged, not fatal
	if err := checkLoginEndpoints(login(), log); err != nil {
		t.Errorf("unreachable issuer: %v", err)
	}
}

// TestCheckLoginEndpointsLeavesTheProviderCache: an issuer that fails the
// check at start is asked again by the provider on first use.
func TestCheckLoginEndpointsLeavesTheProviderCache(t *testing.T) {
	var up atomic.Bool
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if !up.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer": srv.URL, "jwks_uri": srv.URL + "/jwks",
			"authorization_endpoint": srv.URL + "/authorize", "token_endpoint": srv.URL + "/token",
		})
	}))
	defer srv.Close()
	p, err := oidc.New(oidc.Config{Name: "p", Issuer: srv.URL, Audiences: []string{"a"}, Mapfile: "/dev/null", HTTPClient: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	if err := checkLoginEndpoints(webui.Login{Provider: p, ProviderName: "p"}, slog.New(slog.NewTextHandler(io.Discard, nil))); err != nil {
		t.Fatalf("an unreachable issuer failed the check: %v", err)
	}
	up.Store(true)
	d, err := p.Discovery(t.Context())
	if err != nil || d.TokenEndpoint == "" {
		t.Errorf("the provider's first fetch after the check: %+v, %v", d, err)
	}
}

// TestCheckLinkProvidersLeavesTheProviderCache: a link provider (here
// also the login provider) whose issuer fails the check at start is asked
// again on first use: a login right after the issuer comes up succeeds.
func TestCheckLinkProvidersLeavesTheProviderCache(t *testing.T) {
	var up atomic.Bool
	var fetches atomic.Int32
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fetches.Add(1)
		if !up.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer": srv.URL, "jwks_uri": srv.URL + "/jwks",
			"authorization_endpoint": srv.URL + "/authorize", "token_endpoint": srv.URL + "/token",
		})
	}))
	defer srv.Close()
	p, err := oidc.New(oidc.Config{Name: "p", Issuer: srv.URL, Audiences: []string{"a"}, Mapfile: "/dev/null", HTTPClient: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	checkLinkProviders([]webui.LinkProvider{{Prover: p, Settings: auth.LinkSettings{Provider: "p", ClientID: "iri-link"}}},
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	if n := fetches.Load(); n != 1 {
		t.Fatalf("the check fetched the discovery document %d times, want 1", n)
	}
	up.Store(true)
	d, err := p.Discovery(t.Context())
	if err != nil || d.AuthorizationEndpoint == "" {
		t.Errorf("the provider's first fetch after the check: %+v, %v", d, err)
	}
}
