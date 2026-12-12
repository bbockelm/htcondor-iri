package htcapi_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/bbockelm/htcondor-iri/auth/htcapi"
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
