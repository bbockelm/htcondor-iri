// Package iriaudit records the server's state-changing actions as
// application events in the daemon's audit journal (golang-htcondor's
// audit package): job and task changes, refused tokens, minted tokens,
// issuer keys, incident, event, resource status and service mode changes,
// and the privilege drop.
//
// No event carries a token, a key or a request body. An event names the
// mapped local user (Actor and Target), the token's issuer and subject and
// the provider that accepted it, the request id, the outcome, and the job
// or task id (Subject).
package iriaudit

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/htcondor/golang-htcondor/audit"

	"github.com/bbockelm/htcondor-iri/iri"
	"github.com/bbockelm/htcondor-iri/principal"
)

// Event types. Every one starts "app.iri." except TokenIssued, which is
// the type golang-htcondor's web API records minted tokens under.
//
//nolint:gosec // G101: event type names, not credentials
const (
	JobSubmit         = "app.iri.job.submit"
	JobUpdate         = "app.iri.job.update"
	JobCancel         = "app.iri.job.cancel"
	TaskSubmit        = "app.iri.task.submit"
	TaskDelete        = "app.iri.task.delete"
	AuthRefused       = "app.iri.auth.refused"
	TokenIssued       = audit.AppTokenIssued
	IssuerKey         = "app.iri.issuer.key"
	Incident          = "app.iri.incident"
	StatusEvent       = "app.iri.event"
	Mode              = "app.iri.mode"
	ResourceStatus    = "app.iri.resource.status"
	Allocation        = "app.iri.allocation"
	PrivilegesDropped = "app.iri.privileges.dropped"
	TestKey           = "app.iri.testkey"
	WebSessions       = "app.iri.web.sessions.revoke"
	ResourceRename    = "app.iri.resource.rename"
)

// Reasons.
const (
	// ReasonReplay marks a submit or update answered from an earlier
	// request with the same Idempotency-Key.
	ReasonReplay = "idempotent_replay"
)

// maxErrorText bounds the Error text of an event.
const maxErrorText = 512

// Recorder records events into a journal. Its zero value is not usable;
// build one with New. It is safe for concurrent use, and a Recorder with
// no journal attached holds events until Attach.
type Recorder struct {
	now func() time.Time

	mu      sync.Mutex
	j       audit.AppRecorder
	pending []audit.AppEvent

	auth *aggregator
}

// Option configures a Recorder.
type Option func(*Recorder)

// WithClock sets the clock (tests).
func WithClock(now func() time.Time) Option { return func(r *Recorder) { r.now = now } }

// WithAuthWindow sets how long refusals from one client host for one
// reason are counted rather than recorded one by one (default one
// minute).
func WithAuthWindow(d time.Duration) Option {
	return func(r *Recorder) { r.auth.window = d }
}

// New returns a Recorder with no journal: events wait until Attach.
func New(opts ...Option) *Recorder {
	r := &Recorder{now: time.Now}
	r.auth = newAggregator(time.Minute, maxAuthKeys)
	for _, o := range opts {
		o(r)
	}
	return r
}

// maxPending bounds the events held before Attach.
const maxPending = 1024

// Attach sends the events held so far, and every later one, to j. A nil
// j (the daemon keeps no journal) drops them.
func (r *Recorder) Attach(j audit.AppRecorder) {
	r.mu.Lock()
	pend := r.pending
	r.pending = nil
	if j == nil {
		j = discard{}
	}
	r.j = j
	r.mu.Unlock()
	for _, e := range pend {
		j.RecordApp(context.Background(), e)
	}
}

type discard struct{}

func (discard) RecordApp(context.Context, audit.AppEvent) {}

// Record records e, stamping its time if it has none.
func (r *Recorder) Record(ctx context.Context, e audit.AppEvent) {
	if r == nil {
		return
	}
	if e.Time.IsZero() {
		e.Time = r.now()
	}
	r.mu.Lock()
	j := r.j
	if j == nil {
		if len(r.pending) < maxPending {
			r.pending = append(r.pending, e)
		}
		r.mu.Unlock()
		return
	}
	r.mu.Unlock()
	j.RecordApp(ctx, e)
}

// Run records the counts of refused tokens held back, once each window,
// until ctx ends, and then once more.
func (r *Recorder) Run(ctx context.Context) {
	t := time.NewTicker(r.auth.window)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			r.FlushAuth(true)
			return
		case <-t.C:
			r.FlushAuth(false)
		}
	}
}

// FlushAuth records the refusals held back whose window has ended (all of
// them with force).
func (r *Recorder) FlushAuth(force bool) {
	for _, e := range r.auth.flush(r.now(), force) {
		r.Record(context.Background(), e)
	}
}

// AuthRefusedFunc is iri.Deps.AuthRefused: it records a refused request,
// except that refusals from one client host for one reason are recorded
// at most once a window, the next one carrying Details.Repeats, the count
// held back.
func (r *Recorder) AuthRefusedFunc(ctx context.Context, err error) {
	reason := RefusalReason(err)
	host := hostOf(iri.ClientAddr(ctx))
	e, ok := r.auth.add(r.now(), host, reason)
	if !ok {
		return
	}
	e.Details["RequestID"] = iri.RequestID(ctx)
	r.Record(ctx, e)
}

// principalEvent is an event about an action p took.
func principalEvent(ctx context.Context, typ string, p principal.Principal, resourceID string) audit.AppEvent {
	d := map[string]any{"RequestID": iri.RequestID(ctx), "Provider": p.Provider, "Issuer": p.Issuer, "TokenSubject": p.Subject}
	if p.Project != "" {
		d["Project"] = p.Project
	}
	if resourceID != "" {
		d["ResourceID"] = resourceID
	}
	return audit.AppEvent{
		Type:    typ,
		Actor:   p.LocalUser,
		Target:  p.LocalUser,
		Peer:    iri.ClientAddr(ctx),
		Details: d,
	}
}

// setOutcome fills the outcome, reason and error from err.
func setOutcome(e *audit.AppEvent, err error) {
	if err == nil {
		e.Outcome = audit.OutcomeSuccess
		return
	}
	e.Outcome = audit.OutcomeFailure
	var ie *iri.Error
	if !errors.As(err, &ie) {
		e.Reason = "internal"
		e.Error = clip(err.Error())
		return
	}
	e.Details["Status"] = int64(ie.Status)
	e.Error = clip(ie.Detail)
	switch ie.Status {
	case http.StatusUnauthorized:
		e.Outcome, e.Reason = audit.OutcomeDenied, "unauthorized"
	case http.StatusForbidden:
		e.Outcome, e.Reason = audit.OutcomeDenied, "forbidden"
	case http.StatusBadRequest:
		e.Reason = "bad_request"
	case http.StatusNotFound:
		e.Reason = "not_found"
	case http.StatusConflict:
		e.Reason = "conflict"
	case http.StatusUnprocessableEntity:
		e.Reason = "unprocessable"
	case http.StatusNotImplemented:
		e.Reason = "not_implemented"
	case http.StatusServiceUnavailable:
		e.Reason = "unavailable"
	default:
		e.Reason = "error"
	}
}

func clip(s string) string {
	if len(s) > maxErrorText {
		return s[:maxErrorText]
	}
	return s
}

// hostOf is the host part of a host:port address.
func hostOf(addr string) string {
	if h, _, err := net.SplitHostPort(addr); err == nil {
		return h
	}
	return addr
}
