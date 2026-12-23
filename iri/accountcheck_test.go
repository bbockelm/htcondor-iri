package iri

import (
	"context"

	"fmt"
	"net/http"
	"strings"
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

// TestConnectionProblems: an answer caused by the server holding no grant
// for the caller's account, however a backend wrapped it, becomes a 403
// telling the user to sign in to the web interface.
func TestConnectionProblems(t *testing.T) {
	var verdict *Error
	e := newEnv(t, func(d *Deps) {
		allDeps(d)
		d.AccountCheck = func(context.Context, principal.Principal) *Error { return verdict }
	})
	n := 0
	for cause, slug := range map[error]string{
		principal.ErrNotConnected:    ProblemNotConnected,
		principal.ErrConnectionEnded: ProblemConnectionEnded,
	} {
		n++
		verdict = &Error{Status: http.StatusServiceUnavailable, Detail: "The server cannot act as your account right now.",
			Err: fmt.Errorf("token for alice: %w", fmt.Errorf("grant: %w", cause))}
		r := e.do("GET", "/api/v2/account/whoami", goodToken, nil)
		var body map[string]any
		r.json(t, &body)
		detail, _ := body["detail"].(string)
		if r.code != http.StatusForbidden || body["type"] != "http://example.com/problems/"+slug ||
			!strings.Contains(detail, "Sign in to the web interface at http://example.com/") {
			t.Errorf("%s: %d %v", slug, r.code, body)
		}
	}
	if n != 2 {
		t.Fatalf("%d cases", n)
	}
}
