// Package suspension is the per-request account check: every caller that
// maps to an account is checked against the account directory, a
// suspended account is refused with 403 and an account whose standing
// cannot be confirmed with 503, and an account seen becoming suspended
// loses its web sessions and event streams.
package suspension

import (
	"context"
	"errors"
	"net/http"

	"github.com/htcondor/golang-htcondor/audit"

	"github.com/bbockelm/htcondor-iri/account/directory"
	"github.com/bbockelm/htcondor-iri/identity"
	"github.com/bbockelm/htcondor-iri/iri"
)

// Audit event types.
const (
	AuditSuspended   = "app.iri.user.suspended"
	AuditUnsuspended = "app.iri.user.unsuspended"
	// AuditRefused is the type refused requests are recorded under.
	AuditRefused = "app.iri.auth.refused"
	// ReasonSuspended is a refused request's reason.
	ReasonSuspended = "suspended"
)

// ProblemSuspended is the slug of a suspended account's problem type.
const ProblemSuspended = "account-suspended"

// RetryAfter is the Retry-After of a 503, in seconds.
const RetryAfter = "30"

// Guard checks accounts. A nil *Guard, or one without a Checker, accepts
// every account.
type Guard struct {
	// Checker answers from the directory.
	Checker *directory.Checker
	// Host names the AP in a refusal ("suspended on ap.example.org").
	Host string
	// Record records refusals (at most one a minute per account).
	Record func(ctx context.Context, e audit.AppEvent)
}

// Enabled reports whether accounts are checked.
func (g *Guard) Enabled() bool { return g != nil && g.Checker != nil }

// Refusal is a refused account, as the API and the web routes answer
// it.
type Refusal struct {
	Status int
	// Code is "suspended" or "unavailable".
	Code   string
	Detail string
}

// Check checks user: nil when it may act.
func (g *Guard) Check(ctx context.Context, user string) *Refusal {
	if !g.Enabled() {
		return nil
	}
	err := g.Checker.Check(ctx, user)
	if err == nil {
		return nil
	}
	var se *directory.SuspendedError
	if errors.As(err, &se) {
		if g.Checker.Refusal(user) && g.Record != nil {
			g.Record(ctx, audit.AppEvent{
				Type: AuditRefused, Actor: user, Outcome: audit.OutcomeDenied, Reason: ReasonSuspended,
				Details: map[string]any{"DisableReason": se.Reason},
			})
		}
		detail := "The account " + user + " is suspended"
		switch {
		case se.Absent:
			detail = "The account " + user + " has no record"
		}
		if g.Host != "" {
			detail += " on " + g.Host
		}
		if se.Reason != "" {
			detail += ": " + se.Reason
		} else {
			detail += "."
		}
		return &Refusal{Status: http.StatusForbidden, Code: "suspended", Detail: detail}
	}
	return &Refusal{Status: http.StatusServiceUnavailable, Code: "unavailable",
		Detail: "The standing of the account " + user + " cannot be confirmed right now; retry later."}
}

// Problem is r as the API answers it.
func (r *Refusal) Problem() *iri.Error {
	e := iri.NewError(r.Status, "%s", r.Detail)
	if r.Status == http.StatusForbidden {
		e.Problem = ProblemSuspended
		return e
	}
	e.Header = http.Header{"Retry-After": []string{RetryAfter}}
	return e
}

// Standing is the check as the linking rules ask it.
func (g *Guard) Standing(ctx context.Context, user string) error {
	if !g.Enabled() {
		return nil
	}
	err := g.Checker.Check(ctx, user)
	var se *directory.SuspendedError
	if errors.As(err, &se) {
		return errors.Join(identity.ErrSuspendedAccount, err)
	}
	return err
}

// Hooks is what happens when an account is seen becoming suspended.
type Hooks struct {
	// EndSessions ends every web session of user (and so its session
	// tokens) and returns how many there were.
	EndSessions func(user string) int
	// CloseStreams closes user's event streams.
	CloseStreams func(user string)
	Record       func(ctx context.Context, e audit.AppEvent)
}

// OnChange returns the Checker's OnChange for h: a suspended account's
// sessions and streams end and app.iri.user.suspended is recorded; an
// account active again records app.iri.user.unsuspended. Accounts already
// suspended when the server starts lose their sessions too, recorded only
// when there were any.
func (h Hooks) OnChange() func(directory.Change) {
	return func(c directory.Change) {
		ctx := context.Background()
		if !c.Suspended {
			h.record(ctx, audit.AppEvent{Type: AuditUnsuspended, Subject: c.User, Target: c.User, Outcome: audit.OutcomeSuccess,
				Details: map[string]any{"Via": "system"}})
			return
		}
		n := 0
		if h.EndSessions != nil {
			n = h.EndSessions(c.User)
		}
		if h.CloseStreams != nil {
			h.CloseStreams(c.User)
		}
		if c.Initial && n == 0 {
			return
		}
		h.record(ctx, audit.AppEvent{Type: AuditSuspended, Subject: c.User, Target: c.User, Outcome: audit.OutcomeSuccess, Reason: c.Reason,
			Details: map[string]any{"Via": "system", "Sessions": n}})
	}
}

func (h Hooks) record(ctx context.Context, e audit.AppEvent) {
	if h.Record != nil {
		h.Record(ctx, e)
	}
}
