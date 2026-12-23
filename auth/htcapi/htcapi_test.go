package htcapi_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/bbockelm/htcondor-iri/auth/htcapi"
	"github.com/bbockelm/htcondor-iri/auth/htcapi/htcapitest"
)

// TestWhoami: whoami's answers, as the login reads them.
func TestWhoami(t *testing.T) {
	answers := map[string]string{
		"alice":   `{"authenticated": true, "user": "alice"}`,
		"domain":  `{"authenticated": true, "user": "alice@example.org"}`,
		"foreign": `{"authenticated": true, "user": "alice@other.org"}`,
		"nobody":  `{"authenticated": false}`,
		"empty":   `{"authenticated": true, "user": ""}`,
		"garbage": `not json`,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := r.Header.Get("Authorization")[len("Bearer "):]
		if tok == "unauthorized" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if tok == "broken" {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_, _ = w.Write([]byte(answers[tok]))
	}))
	defer srv.Close()
	p, err := htcapi.New(htcapi.Config{Issuer: srv.URL, UIDDomain: "example.org", HTTPClient: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	if p.WhoamiURL() != srv.URL+"/api/v1/whoami" {
		t.Errorf("whoami URL %s", p.WhoamiURL())
	}
	n := 0
	for tok, want := range map[string]struct {
		user string
		err  error
	}{
		"alice": {"alice", nil}, "domain": {"alice", nil},
		"foreign": {"", htcapi.ErrForeignDomain}, "nobody": {"", htcapi.ErrNotAuthenticated}, "empty": {"", htcapi.ErrNotAuthenticated},
		"unauthorized": {"", htcapi.ErrNotAuthenticated}, "garbage": {"", htcapi.ErrUnavailable}, "broken": {"", htcapi.ErrUnavailable},
	} {
		u, err := p.Whoami(context.Background(), tok)
		if u != want.user || (want.err == nil) != (err == nil) || (want.err != nil && !errors.Is(err, want.err)) {
			t.Errorf("%s: %q %v, want %q %v", tok, u, err, want.user, want.err)
		}
		n++
	}
	if _, err := p.Authenticate(context.Background(), "x.y.z"); !errors.Is(err, htcapi.ErrLoginOnly) {
		t.Errorf("Authenticate: %v", err)
	}
	if n != 8 {
		t.Fatalf("%d cases", n)
	}
}

func TestMetadata(t *testing.T) {
	body := `{"issuer":"x"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) }))
	defer srv.Close()
	p, _ := htcapi.New(htcapi.Config{Issuer: srv.URL, HTTPClient: srv.Client()})
	if _, err := p.Metadata(context.Background()); !errors.Is(err, htcapi.ErrUnavailable) {
		t.Errorf("metadata without endpoints: %v", err)
	}
	body = `{"authorization_endpoint":"https://a/authz","token_endpoint":"https://a/token"}`
	if m, err := p.Metadata(context.Background()); err != nil || m.TokenEndpoint != "https://a/token" {
		t.Errorf("metadata %+v %v", m, err)
	}
	if _, err := htcapi.New(htcapi.Config{Issuer: "not a url"}); err == nil {
		t.Error("a bad issuer was accepted")
	}
}

// TestRefresh: a refresh rotates the refresh token; refusals are
// TokenErrors, and only invalid_grant and invalid_scope end the grant; a
// status outside the OAuth2 contract is ErrUnavailable; a reused refresh
// token ends the grant.
func TestRefresh(t *testing.T) {
	api := htcapitest.Start(t, "iri", "secret")
	p, err := htcapi.New(htcapi.Config{Issuer: api.URL, HTTPClient: api.Client()})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	_, first := api.Grant("alice", "offline_access", "htcondor:idtoken", "condor:/READ")
	tok, err := p.Refresh(ctx, first, "iri", "secret")
	if err != nil || tok.RefreshToken == "" || tok.RefreshToken == first || tok.ExpiresIn != 3600 {
		t.Fatalf("refresh: rotated %v, expires_in %d, err %v", tok.RefreshToken != first, tok.ExpiresIn, err)
	}
	if _, err := p.Refresh(ctx, tok.RefreshToken, "iri", "wrong"); !isCode(err, "invalid_client", false) {
		t.Errorf("wrong secret: %v", err)
	}
	api.SetRefreshStatus(http.StatusBadGateway)
	if _, err := p.Refresh(ctx, tok.RefreshToken, "iri", "secret"); !errors.Is(err, htcapi.ErrUnavailable) {
		t.Errorf("502: %v", err)
	}
	api.SetRefreshStatus(0)
	api.SetRefreshError("invalid_scope")
	if _, err := p.Refresh(ctx, tok.RefreshToken, "iri", "secret"); !isCode(err, "invalid_scope", true) {
		t.Errorf("invalid_scope: %v", err)
	}
	api.SetRefreshError("")
	if _, err := p.Refresh(ctx, first, "iri", "secret"); !isCode(err, "invalid_grant", true) {
		t.Errorf("reused refresh token: %v", err)
	}
	if n := api.LiveGrants("alice"); n != 0 {
		t.Errorf("a reused refresh token left %d grants live", n)
	}
	_, other := api.Grant("bob", "offline_access")
	if err := p.RevokeRefresh(ctx, other, "iri", "secret"); err != nil || api.LiveGrants("bob") != 0 {
		t.Errorf("revoking the refresh token: %v, %d live", err, api.LiveGrants("bob"))
	}
}

func isCode(err error, code string, ended bool) bool {
	var te *htcapi.TokenError
	return errors.As(err, &te) && te.Code == code && te.GrantEnded() == ended
}
