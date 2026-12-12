// Package jwtauth verifies bearer JWTs against an OIDC issuer's published
// keys. It is shared by the amsc and oidc authenticators: it checks the
// signature, algorithm, iss, aud, exp, nbf and iat, and leaves the mapping
// to a local user to its callers.
package jwtauth

import "errors"

// Refusal reasons. Every error Verify returns wraps exactly one of these,
// so callers and tests can tell why a token was refused with errors.Is.
var (
	ErrMalformed    = errors.New("token is not a well-formed signed JWT")
	ErrAlgorithm    = errors.New("token signing algorithm is not accepted")
	ErrUnknownKey   = errors.New("token signing key is not in the issuer's key set")
	ErrSignature    = errors.New("token signature does not verify")
	ErrIssuer       = errors.New("token issuer is not the configured issuer")
	ErrAudience     = errors.New("token audience is not an exact match for this service")
	ErrExpired      = errors.New("token has expired")
	ErrNoExpiry     = errors.New("token has no exp claim")
	ErrNotYetValid  = errors.New("token is not valid yet")
	ErrKeysUnusable = errors.New("issuer key set is unavailable")
)
