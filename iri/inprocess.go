package iri

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"io"
	"net/http"

	"github.com/bbockelm/htcondor-iri/internal/ratelimit"
	"github.com/bbockelm/htcondor-iri/principal"
)

// In-process calls: the web interface calls the API's handler as its
// logged-in user, so the request takes the API's whole path (routing,
// enablement, rate limits, validation, the backend's policy) like a
// client's. The request carries a random bearer token, and its context
// carries the same token with the principal; authenticate accepts the
// token only with that context. Context values cannot come from the
// network, so the token works for that one call and nowhere else.

type inProcessKey struct{}

type inProcessCall struct {
	token string
	p     principal.Principal
}

// NewInProcessRequest returns a request to the API handler that
// authenticates as p. p.LocalUser must not be empty.
func NewInProcessRequest(ctx context.Context, method, target string, body io.Reader, p principal.Principal) (*http.Request, error) {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // crypto/rand.Read never fails
	token := base64.RawURLEncoding.EncodeToString(b)
	// The request that makes the call was charged; the call is not.
	ctx = context.WithValue(ratelimit.Detach(ctx), inProcessKey{}, &inProcessCall{token: token, p: p})
	r, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, err
	}
	r.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	r.Header.Set("Accept", "application/json")
	return r, nil
}

// inProcessPrincipal is the principal of an in-process call whose bearer
// token is token.
func inProcessPrincipal(ctx context.Context, token string) (principal.Principal, bool) {
	c, ok := ctx.Value(inProcessKey{}).(*inProcessCall)
	if !ok || c.p.LocalUser == "" || subtle.ConstantTimeCompare([]byte(c.token), []byte(token)) != 1 {
		return principal.Principal{}, false
	}
	return c.p, true
}

type testJobKey struct{}

// TestJobHeader on a launchJob request with a web session token
// (principal.Session) marks the job a test job. On any other credential
// it is ignored.
const TestJobHeader = "X-IRI-Test-Job"

// TestJobBurst test jobs an account may submit at once; then one a minute.
const TestJobBurst = 5

var testJobRate = ratelimit.Rate{PerSecond: 1.0 / 60, Burst: TestJobBurst}

// WithTestJob marks the jobs submitted with ctx as test jobs: the
// backends add IriTestJob = true. Only a launchJob request with a session
// token and TestJobHeader sets it; a JobSpec cannot.
func WithTestJob(ctx context.Context) context.Context {
	return context.WithValue(ctx, testJobKey{}, true)
}

// IsTestJob reports whether ctx is a test job's submission.
func IsTestJob(ctx context.Context) bool {
	v, _ := ctx.Value(testJobKey{}).(bool)
	return v
}
