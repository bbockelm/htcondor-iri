package iriaudit

import (
	"errors"
	"sync"
	"time"

	"github.com/htcondor/golang-htcondor/audit"

	"github.com/bbockelm/htcondor-iri/auth"
	"github.com/bbockelm/htcondor-iri/auth/amsc"
	"github.com/bbockelm/htcondor-iri/auth/jwtauth"
	"github.com/bbockelm/htcondor-iri/auth/oidc"
	"github.com/bbockelm/htcondor-iri/iri"
)

// refusalReasons maps each authentication error to the stable reason an
// auth.refused event carries, most specific first.
var refusalReasons = []struct {
	err    error
	reason string
}{
	{iri.ErrNoBearerToken, "missing_token"},
	{amsc.ErrRevoked, "revoked"},
	{amsc.ErrRevocationUnchecked, "revocation_unchecked"},
	{amsc.ErrUserinfoRefused, "userinfo_refused"},
	{amsc.ErrMissingClaim, "missing_claim"},
	{oidc.ErrMissingSubject, "missing_claim"},
	{oidc.ErrUnmapped, "unmapped"},
	{auth.ErrUnknownIssuer, "unknown_issuer"},
	{jwtauth.ErrMalformed, "malformed"},
	{jwtauth.ErrAlgorithm, "algorithm"},
	{jwtauth.ErrUnknownKey, "unknown_key"},
	{jwtauth.ErrSignature, "bad_signature"},
	{jwtauth.ErrIssuer, "wrong_issuer"},
	{jwtauth.ErrAudience, "wrong_audience"},
	{jwtauth.ErrExpired, "expired"},
	{jwtauth.ErrNoExpiry, "no_expiry"},
	{jwtauth.ErrNotYetValid, "not_yet_valid"},
	{jwtauth.ErrKeysUnusable, "issuer_keys_unavailable"},
}

// RefusalReason is the stable reason code for an authentication refusal:
// one of the reasons above, or "invalid_token".
func RefusalReason(err error) string {
	for _, r := range refusalReasons {
		if errors.Is(err, r.err) {
			return r.reason
		}
	}
	return "invalid_token"
}

// maxAuthKeys bounds the client hosts tracked one by one; beyond it, new
// hosts share one entry per reason.
const maxAuthKeys = 4096

// otherHosts names the shared entry.
const otherHosts = "*"

type authKey struct{ host, reason string }

type authEntry struct {
	start time.Time // when the window began (the last recorded event)
	held  int64     // refusals held back since
}

// aggregator turns a flood of refusals into one event per client host and
// reason per window.
type aggregator struct {
	window time.Duration
	max    int

	mu      sync.Mutex
	entries map[authKey]*authEntry
}

func newAggregator(window time.Duration, max int) *aggregator {
	return &aggregator{window: window, max: max, entries: map[authKey]*authEntry{}}
}

func refusalEvent(host, reason string, repeats int64) audit.AppEvent {
	e := audit.AppEvent{
		Type:    AuthRefused,
		Outcome: audit.OutcomeDenied,
		Reason:  reason,
		Details: map[string]any{},
	}
	if host != otherHosts {
		e.Peer = host
	}
	if repeats > 0 {
		e.Details["Repeats"] = repeats
	}
	return e
}

// add counts one refusal. It returns the event to record now, or false
// when the refusal is held back.
func (a *aggregator) add(now time.Time, host, reason string) (audit.AppEvent, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	k := authKey{host, reason}
	ent, ok := a.entries[k]
	if !ok && len(a.entries) >= a.max {
		k.host = otherHosts
		ent, ok = a.entries[k]
	}
	if ok && now.Sub(ent.start) < a.window && !now.Before(ent.start) {
		ent.held++
		return audit.AppEvent{}, false
	}
	var held int64
	if ok {
		held = ent.held
	}
	a.entries[k] = &authEntry{start: now}
	return refusalEvent(k.host, reason, held), true
}

// flush returns an event for every entry whose window has ended with
// refusals held back (every entry holding any, with force), and forgets
// the entries whose window has ended.
func (a *aggregator) flush(now time.Time, force bool) []audit.AppEvent {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []audit.AppEvent
	for k, ent := range a.entries {
		ended := now.Sub(ent.start) >= a.window || now.Before(ent.start)
		if !ended && !force {
			continue
		}
		if ent.held > 0 {
			out = append(out, refusalEvent(k.host, k.reason, ent.held))
			ent.held = 0
		}
		if ended {
			delete(a.entries, k)
		}
	}
	return out
}
