package iri

import (
	"context"

	"fmt"
	"net/http"
	"testing"

	"github.com/bbockelm/htcondor-iri/principal"
)

// unavailableAuth refuses with principal.ErrUnavailable: the token
// verified but its links cannot be read.
type unavailableAuth struct{}

func (unavailableAuth) Authenticate(context.Context, string) (principal.Principal, error) {
	return principal.Principal{}, fmt.Errorf("links: %w", principal.ErrUnavailable)
}

// TestAccountCheck: the check runs for every secured operation, with the
// caller, before the operation; its refusal is the answer; public
// operations are not checked.
func TestAccountCheck(t *testing.T) {
	var seen []string
	verdict := (*Error)(nil)
	e := newEnv(t, func(d *Deps) {
		allDeps(d)
		d.AccountCheck = func(_ context.Context, p principal.Principal) *Error {
			seen = append(seen, p.LocalUser)
			return verdict
		}
	})
	if r := e.do("GET", "/api/v2/account/whoami", goodToken, nil); r.code != http.StatusOK {
		t.Fatalf("whoami: %d %s", r.code, r.body)
	}
	verdict = &Error{Status: http.StatusForbidden, Detail: "The account alice is suspended on ap.example.org: review", Problem: "account-suspended"}
	r := e.do("GET", "/api/v2/account/whoami", goodToken, nil)
	var body map[string]any
	r.json(t, &body)
	if r.code != http.StatusForbidden || body["type"] != "http://example.com/problems/account-suspended" || body["detail"] != verdict.Detail {
		t.Errorf("suspended: %d %v", r.code, body)
	}
	verdict = Unavailable("unknown standing")
	verdict.Header = http.Header{"Retry-After": {"30"}}
	if r := e.do("GET", "/api/v2/account/whoami", goodToken, nil); r.code != http.StatusServiceUnavailable || r.header.Get("Retry-After") != "30" {
		t.Errorf("unavailable: %d %v", r.code, r.header)
	}
	// Public operations are not checked.
	n := len(seen)
	if r := e.do("GET", "/api/v2/facility", "", nil); r.code != http.StatusOK {
		t.Errorf("facility: %d", r.code)
	}
	if len(seen) != n || n != 3 {
		t.Errorf("checked %v", seen)
	}
}

// TestMappingUnavailable: a token refused because its mapping cannot be
// read answers 503, not 401.
func TestMappingUnavailable(t *testing.T) {
	e := newEnv(t, func(d *Deps) { d.Authenticators = []principal.Authenticator{unavailableAuth{}} })
	r := e.do("GET", "/api/v2/account/whoami", "any", nil)
	if r.code != http.StatusServiceUnavailable || r.header.Get("Retry-After") != "30" {
		t.Errorf("%d %v %s", r.code, r.header, r.body)
	}
	e = newEnv(t, nil)
	if r := e.do("GET", "/api/v2/account/whoami", "bad", nil); r.code != http.StatusUnauthorized {
		t.Errorf("a bad token: %d", r.code)
	}
}
