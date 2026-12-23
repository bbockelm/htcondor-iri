// Package principal defines the authenticated caller shared by the
// authenticators and the API handlers.
package principal

import (
	"context"
	"errors"
)

// ErrUnavailable marks a refusal because the caller's mapping could not
// be read (the identity links' store is unreachable): the API answers it
// with 503, not 401.
var ErrUnavailable = errors.New("the caller's account mapping cannot be read now")

// ErrNotConnected marks a refusal because the server holds no grant to act
// as the caller's account (IRI_USER_CREDENTIALS = htcondor-api): the user
// has not logged in to the web interface. The API answers it with 403.
var ErrNotConnected = errors.New("the account is not connected to this server: sign in to the web interface to connect it")

// ErrConnectionEnded marks a refusal because the access point ended the
// grant the server held for the caller's account. The API answers it with
// 403.
var ErrConnectionEnded = errors.New("the access point ended this server's access to the account: sign in to the web interface to connect it again")

// Principal is a caller whose bearer token has been verified and mapped to
// a local account.
type Principal struct {
	// LocalUser is the local account the caller acts as. Never empty.
	LocalUser string
	// Provider is the configured name of the authenticator that accepted
	// the token (an IRI_AUTH_PROVIDERS entry).
	Provider string
	// Issuer and Subject are the token's iss and sub claims.
	Issuer  string
	Subject string
	// Project is the AmSC project context, when the token carried one.
	Project string
	// TestKey is the kid of the temporary verification key that accepted
	// the token (a test token, `htcondor-iri test-token`), or "".
	TestKey string
	// Session is set for a web interface session token: the caller is a
	// page of the web interface acting for its logged-in user, and this is
	// a prefix of the session's hash, for logs. "" for any other
	// credential.
	Session string
}

// Authenticator verifies a bearer token and maps it to a local account.
// It returns an error for any token it does not accept; callers answer
// that with 401.
type Authenticator interface {
	Authenticate(ctx context.Context, bearer string) (Principal, error)
}

type ctxKey struct{}

// With returns a context carrying p.
func With(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, ctxKey{}, p)
}

// From returns the Principal carried by ctx, if any.
func From(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(ctxKey{}).(Principal)
	return p, ok
}
