package iri

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"

	"github.com/bbockelm/htcondor-iri/principal"
)

// RequestIDHeader is the response header carrying the request's id, which
// the access log and the audit journal record too.
const RequestIDHeader = "X-Request-Id"

// ErrNoBearerToken is the refusal of a request without a usable
// Authorization: Bearer header.
var ErrNoBearerToken = errors.New("no bearer token")

// errNoAuthenticator refuses every token when no provider is configured.
var errNoAuthenticator = errors.New("no authentication provider is configured")

type requestKey struct{}

type requestInfo struct {
	id     string
	client string
}

// RequestID returns the id the handler gave the request ctx belongs to,
// or "" outside a request.
func RequestID(ctx context.Context) string {
	ri, _ := ctx.Value(requestKey{}).(requestInfo)
	return ri.id
}

// ClientAddr returns the network address (host:port) of the client of the
// request ctx belongs to, or "" outside a request. It is the connection's
// peer, not a forwarded header.
func ClientAddr(ctx context.Context) string {
	ri, _ := ctx.Value(requestKey{}).(requestInfo)
	return ri.client
}

// WithRequest returns ctx as the handler would give a request with this
// id from this client address; for tests of code that reads them.
func WithRequest(ctx context.Context, id, client string) context.Context {
	return context.WithValue(ctx, requestKey{}, requestInfo{id: id, client: client})
}

// newRequestID returns 16 random bytes in hex.
func newRequestID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b) // crypto/rand.Read never fails
	return hex.EncodeToString(b)
}

func (h *handler) authRefused(ctx context.Context, err error) {
	if h.deps.AuthRefused != nil {
		h.deps.AuthRefused(ctx, err)
	}
}

func (h *handler) authAccepted(ctx context.Context, p principal.Principal) {
	if h.deps.AuthAccepted != nil {
		h.deps.AuthAccepted(ctx, p)
	}
}
