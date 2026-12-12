package identity

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/htcondor/golang-htcondor/audit"
)

// Audit event types.
const (
	AuditLinked      = "app.iri.identity.linked"
	AuditUnlinked    = "app.iri.identity.unlinked"
	AuditLinkRefused = "app.iri.identity.link_refused"
	// AuditListRefused is an administrators' list of links refused to a
	// caller who is not one.
	AuditListRefused = "app.iri.identity.list"
)

// Refusal reasons (the link_refused event's Reason).
const (
	ReasonTaken            = "taken"
	ReasonStale            = "stale"
	ReasonVerification     = "verification"
	ReasonPrivileged       = "privileged"
	ReasonSuspended        = "suspended"
	ReasonDisabledProvider = "disabled_provider"
)

// Unlink reasons (the unlinked event's Reason).
const (
	UnlinkUser        = "user"
	UnlinkAdmin       = "admin"
	UnlinkProvisioned = "provisioned"
)

// Surfaces.
const (
	SurfaceWeb  = "web"
	SurfaceAPI  = "api"
	SurfaceCLI  = "cli"
	SurfaceSCIM = "scim"
)

// RefusedError is a link refused by a rule; Reason is one of the
// Reason* constants.
type RefusedError struct {
	Reason string
	Err    error
}

func (e *RefusedError) Error() string { return e.Err.Error() }

func (e *RefusedError) Unwrap() error { return e.Err }

// Refused returns a RefusedError.
func Refused(reason string, err error) error { return &RefusedError{Reason: reason, Err: err} }

// RefusalReason is err's Reason, "" when it is not a RefusedError.
func RefusalReason(err error) string {
	var re *RefusedError
	if errors.As(err, &re) {
		return re.Reason
	}
	return ""
}

// Proof is a proved external identity.
type Proof struct {
	// Provider is the IRI_AUTH_PROVIDERS entry that verified it.
	Provider string
	Issuer   string
	Subject  string
	// Via is ViaBrowser, ViaAdmin or ViaProvisioned.
	Via string
	// VerifiedAt is the issuer login's auth_time; zero for an
	// administrator's or a provisioned link (the time of the link).
	VerifiedAt time.Time
	// Email and Name are display claims of the proof.
	Email, Name string
}

// Actor is who asks for a link or an unlink.
type Actor struct {
	// User is the acting account (the logged-in user, the administrator,
	// "scim:<client>" for a provisioning client).
	User string
	// Surface is SurfaceWeb, SurfaceAPI, SurfaceCLI or SurfaceSCIM.
	Surface   string
	Peer      string
	RequestID string
}

// Standing reports an account's standing: nil when it may act, an error
// wrapping ErrSuspendedAccount when it is suspended, another error when
// the directory cannot answer.
type Standing func(ctx context.Context, user string) error

// ErrSuspendedAccount marks a suspended account in a Standing answer.
var ErrSuspendedAccount = errors.New("the account is suspended")

// LinkerOptions configures a Linker.
type LinkerOptions struct {
	Store *Store
	// Reserved returns the accounts no link may name.
	Reserved func() Reserved
	// Enabled reports whether the named provider takes links
	// (IRI_AUTH_<p>_LINKS) and its issuer; nil: none does.
	Enabled func(provider string) (issuer string, ok bool)
	// Standing checks the account in the directory; nil: every account
	// is active.
	Standing Standing
	// Record records audit events; nil: none.
	Record func(ctx context.Context, e audit.AppEvent)
	Now    func() time.Time
}

// Linker applies the linking rules over a Store.
type Linker struct {
	o LinkerOptions
}

// NewLinker returns a Linker.
func NewLinker(o LinkerOptions) *Linker {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Reserved == nil {
		o.Reserved = func() Reserved { return Reserved{"root": true, "condor": true} }
	}
	return &Linker{o: o}
}

// Store returns the link store.
func (k *Linker) Store() *Store { return k.o.Store }

// Link links the proved identity to account: the account must be a plain
// account name, not reserved, and active; the provider must take links;
// and the identity must be linked to no other account (first link wins).
// A refused link records app.iri.identity.link_refused, a link
// app.iri.identity.linked.
func (k *Linker) Link(ctx context.Context, account string, p Proof, a Actor) (Link, error) {
	l, err := k.link(ctx, account, p, a)
	if err != nil {
		k.Refuse(ctx, account, p, a, err)
		return l, err
	}
	return l, nil
}

// Check applies the rules a link must meet before it is written: a proof
// naming an issuer and a subject, of a provider that takes links, for a
// plain, unreserved and active account. It writes nothing and records
// nothing.
func (k *Linker) Check(ctx context.Context, account string, p Proof) error {
	if p.Issuer == "" || p.Subject == "" {
		return Refused(ReasonVerification, errors.New("the proof names no issuer or subject"))
	}
	if k.o.Enabled == nil {
		return Refused(ReasonDisabledProvider, fmt.Errorf("provider %q does not take links", p.Provider))
	}
	iss, ok := k.o.Enabled(p.Provider)
	if !ok {
		return Refused(ReasonDisabledProvider, fmt.Errorf("provider %q does not take links", p.Provider))
	}
	if iss != p.Issuer {
		return Refused(ReasonVerification, fmt.Errorf("the proof's issuer %q is not provider %q's", p.Issuer, p.Provider))
	}
	if err := k.o.Reserved().CheckAccount(account); err != nil {
		return Refused(ReasonPrivileged, err)
	}
	if k.o.Standing != nil {
		if err := k.o.Standing(ctx, account); err != nil {
			if errors.Is(err, ErrSuspendedAccount) {
				return Refused(ReasonSuspended, err)
			}
			return fmt.Errorf("%w: %w", ErrUnavailable, err)
		}
	}
	return nil
}

func (k *Linker) link(ctx context.Context, account string, p Proof, a Actor) (Link, error) {
	if err := k.Check(ctx, account, p); err != nil {
		return Link{}, err
	}
	now := k.o.Now().UTC().Truncate(time.Second)
	verified := p.VerifiedAt
	if verified.IsZero() {
		verified = now
	}
	l, _, err := k.o.Store.Put(ctx, Link{
		Issuer: p.Issuer, Subject: p.Subject, User: account, Provider: p.Provider, Via: p.Via,
		LinkedAt: now, VerifiedAt: verified.UTC().Truncate(time.Second),
		LinkedBy: a.User, Email: p.Email, Name: p.Name,
	})
	switch {
	case errors.Is(err, ErrTaken):
		// The other account is not named.
		return Link{}, Refused(ReasonTaken, errors.New("this identity is linked to another account; it must be unlinked there first"))
	case err != nil:
		return Link{}, err
	}
	reason := ""
	if l.Via == ViaProvisioned {
		reason = UnlinkProvisioned
	}
	k.record(ctx, AuditLinked, l.User, l.Issuer, l.Subject, l.Provider, l.Via, l.ID, a, audit.OutcomeSuccess, reason, nil)
	return l, nil
}

// Refuse records app.iri.identity.link_refused for a link refused
// before Link was asked (a stale proof, a proof that did not verify).
// An err that is not a RefusedError records the failure with no reason.
func (k *Linker) Refuse(ctx context.Context, account string, p Proof, a Actor, err error) {
	outcome := audit.OutcomeDenied
	reason := RefusalReason(err)
	if reason == "" {
		outcome = audit.OutcomeFailure
		reason = "unavailable"
	}
	k.record(ctx, AuditLinkRefused, account, p.Issuer, p.Subject, p.Provider, p.Via, "", a, outcome, reason, err)
}

// Unlink removes the link id. owner, when not "", is the account the
// link must belong to (a user removing their own); another's is
// ErrNotFound. reason is UnlinkUser, UnlinkAdmin or UnlinkProvisioned.
func (k *Linker) Unlink(ctx context.Context, id, owner, reason string, a Actor) (Link, error) {
	l, err := k.o.Store.Get(ctx, id)
	if err == nil && owner != "" && l.User != owner {
		err = ErrNotFound
	}
	if err == nil {
		err = k.o.Store.Delete(ctx, l)
	}
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return Link{}, err
		}
		k.record(ctx, AuditUnlinked, l.User, l.Issuer, l.Subject, l.Provider, l.Via, id, a, audit.OutcomeFailure, reason, err)
		return Link{}, err
	}
	k.record(ctx, AuditUnlinked, l.User, l.Issuer, l.Subject, l.Provider, l.Via, l.ID, a, audit.OutcomeSuccess, reason, nil)
	return l, nil
}

func (k *Linker) record(ctx context.Context, typ, account, issuer, subject, provider, via, id string, a Actor, outcome, reason string, err error) {
	if k.o.Record == nil {
		return
	}
	d := map[string]any{"Issuer": issuer, "IdentitySubject": subject, "Provider": provider, "Via": via, "Surface": a.Surface}
	if id != "" {
		d["LinkId"] = id
	}
	if a.RequestID != "" {
		d["RequestID"] = a.RequestID
	}
	e := audit.AppEvent{Type: typ, Actor: a.User, Target: account, Subject: account, Peer: a.Peer, Outcome: outcome, Reason: reason, Details: d}
	if err != nil {
		msg := err.Error()
		if len(msg) > 512 {
			msg = msg[:512]
		}
		e.Error = msg
	}
	k.o.Record(ctx, e)
}
