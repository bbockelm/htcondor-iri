package iriaudit

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/audit"

	"github.com/bbockelm/htcondor-iri/api"
	"github.com/bbockelm/htcondor-iri/auth/jwtauth"
	"github.com/bbockelm/htcondor-iri/iri"
	"github.com/bbockelm/htcondor-iri/principal"
)

// journal collects recorded events.
type journal struct {
	mu  sync.Mutex
	evs []audit.AppEvent
}

func (j *journal) RecordApp(_ context.Context, e audit.AppEvent) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.evs = append(j.evs, e)
}

func (j *journal) events() []audit.AppEvent {
	j.mu.Lock()
	defer j.mu.Unlock()
	return append([]audit.AppEvent(nil), j.evs...)
}

// clock is a settable clock.
type clock struct{ t time.Time }

func (c *clock) now() time.Time          { return c.t }
func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }
func newRecorder(c *clock) (*Recorder, *journal) {
	r := New(WithClock(c.now), WithAuthWindow(time.Minute))
	j := &journal{}
	r.Attach(j)
	return r, j
}

func TestAttachHoldsEarlyEvents(t *testing.T) {
	r := New()
	r.Record(context.Background(), audit.AppEvent{Type: PrivilegesDropped})
	j := &journal{}
	r.Attach(j)
	r.Record(context.Background(), audit.AppEvent{Type: IssuerKey})
	if evs := j.events(); len(evs) != 2 || evs[0].Type != PrivilegesDropped || evs[0].Time.IsZero() {
		t.Errorf("events %+v", evs)
	}

	// No journal: held events are dropped, not delivered to nil.
	r = New()
	r.Record(context.Background(), audit.AppEvent{Type: PrivilegesDropped})
	r.Attach(nil)
	r.Record(context.Background(), audit.AppEvent{Type: IssuerKey})
}

func TestAuthRefusedAggregates(t *testing.T) {
	c := &clock{t: time.Unix(1_800_000_000, 0)}
	r, j := newRecorder(c)
	refuse := func(addr string, err error) {
		r.AuthRefusedFunc(iri.WithRequest(context.Background(), "req-"+addr, addr), err)
	}
	expired := fmt.Errorf("amsc: %w", jwtauth.ErrExpired)
	for range 5 {
		refuse("192.0.2.1:1000", expired)
	}
	refuse("192.0.2.1:1001", iri.ErrNoBearerToken)
	refuse("192.0.2.2:1000", expired)
	evs := j.events()
	if len(evs) != 3 {
		t.Fatalf("recorded %d events in the first window, want 3: %+v", len(evs), evs)
	}
	if evs[0].Type != AuthRefused || evs[0].Outcome != audit.OutcomeDenied || evs[0].Reason != "expired" ||
		evs[0].Peer != "192.0.2.1" || evs[0].Details["RequestID"] != "req-192.0.2.1:1000" {
		t.Errorf("first %+v", evs[0])
	}
	if evs[1].Reason != "missing_token" || evs[2].Peer != "192.0.2.2" {
		t.Errorf("others %+v %+v", evs[1], evs[2])
	}

	// Before the window ends nothing more is recorded; after, the count
	// held back is.
	r.FlushAuth(false)
	if n := len(j.events()); n != 3 {
		t.Errorf("flush inside the window recorded %d", n-3)
	}
	c.advance(time.Minute)
	r.FlushAuth(false)
	evs = j.events()
	if len(evs) != 4 || evs[3].Details["Repeats"] != int64(4) || evs[3].Peer != "192.0.2.1" || evs[3].Reason != "expired" {
		t.Fatalf("after the window: %+v", evs[3:])
	}
	// A new window starts fresh.
	refuse("192.0.2.1:1000", expired)
	if evs = j.events(); len(evs) != 5 || evs[4].Details["Repeats"] != nil {
		t.Errorf("new window: %+v", evs[4:])
	}
	// Forced, held refusals are recorded at once.
	refuse("192.0.2.1:1000", expired)
	r.FlushAuth(true)
	if evs = j.events(); len(evs) != 6 || evs[5].Details["Repeats"] != int64(1) {
		t.Errorf("forced flush: %+v", evs[5:])
	}
}

func TestAuthRefusedOverflow(t *testing.T) {
	a := newAggregator(time.Minute, 2)
	now := time.Unix(1_800_000_000, 0)
	for i, host := range []string{"a", "b", "c", "d"} {
		e, ok := a.add(now, host, "expired")
		want := host
		if i >= 2 {
			want = ""
		}
		if i == 3 {
			if ok {
				t.Errorf("a fourth host was recorded, not counted: %+v", e)
			}
			continue
		}
		if !ok || e.Peer != want {
			t.Errorf("host %s: %v %+v", host, ok, e)
		}
	}
	evs := a.flush(now, true)
	if len(evs) != 1 || evs[0].Peer != "" || evs[0].Details["Repeats"] != int64(1) {
		t.Errorf("overflow flush: %+v", evs)
	}
}

func TestRefusalReason(t *testing.T) {
	for _, c := range []struct {
		err  error
		want string
	}{
		{iri.ErrNoBearerToken, "missing_token"},
		{fmt.Errorf("x: %w", jwtauth.ErrExpired), "expired"},
		{errors.Join(fmt.Errorf("a: %w", jwtauth.ErrIssuer), fmt.Errorf("b: %w", jwtauth.ErrExpired)), "wrong_issuer"},
		{errors.New("something else"), "invalid_token"},
	} {
		if got := RefusalReason(c.err); got != c.want {
			t.Errorf("RefusalReason(%v) = %q, want %q", c.err, got, c.want)
		}
	}
}

// fakeCompute answers what it is told.
type fakeCompute struct {
	iri.Compute
	res iri.JobResult
	err error
}

func (f *fakeCompute) Submit(context.Context, principal.Principal, string, api.JobSpec, string) (iri.JobResult, error) {
	return f.res, f.err
}

func (f *fakeCompute) Cancel(context.Context, principal.Principal, string, string) error {
	return f.err
}

func TestCompute(t *testing.T) {
	c := &clock{t: time.Unix(1_800_000_000, 0)}
	r, j := newRecorder(c)
	if r.Compute(nil) != nil {
		t.Error("nil compute wrapped")
	}
	f := &fakeCompute{}
	comp := r.Compute(f)
	ctx := iri.WithRequest(context.Background(), "req-1", "192.0.2.9:4000")
	p := principal.Principal{LocalUser: "alice", Provider: "amsc", Issuer: "https://iri.example.org/issuer", Subject: "sub-1", Project: "proj"}

	f.res = iri.JobResult{Job: api.Job{Id: "42.0"}, IdempotencyReply: "miss"}
	_, _ = comp.Submit(ctx, p, "pool-id", api.JobSpec{}, "key-secret")
	f.res.IdempotencyReply = "hit"
	_, _ = comp.Submit(ctx, p, "pool-id", api.JobSpec{}, "key-secret")
	f.err = iri.NotFound("no job 7.0")
	_ = comp.Cancel(ctx, p, "pool-id", "7.0")
	f.err = errors.New("schedd down")
	_ = comp.Cancel(ctx, p, "pool-id", "8.0")

	evs := j.events()
	if len(evs) != 4 {
		t.Fatalf("%d events", len(evs))
	}
	sub := evs[0]
	if sub.Type != JobSubmit || sub.Outcome != audit.OutcomeSuccess || sub.Actor != "alice" || sub.Subject != "42.0" ||
		sub.Peer != "192.0.2.9:4000" || sub.Reason != "" || sub.Details["RequestID"] != "req-1" ||
		sub.Details["Provider"] != "amsc" || sub.Details["Project"] != "proj" || sub.Details["ResourceID"] != "pool-id" ||
		sub.Details["IdempotencyKey"] != true || sub.Details["Idempotency"] != "miss" {
		t.Errorf("submit %+v", sub)
	}
	for _, e := range evs {
		if strings.Contains(fmt.Sprint(e), "key-secret") {
			t.Errorf("the idempotency key was recorded: %+v", e)
		}
	}
	if evs[1].Reason != ReasonReplay || evs[1].Details["Idempotency"] != "hit" {
		t.Errorf("replay %+v", evs[1])
	}
	if evs[2].Type != JobCancel || evs[2].Outcome != audit.OutcomeFailure || evs[2].Reason != "not_found" ||
		evs[2].Details["Status"] != int64(404) || evs[2].Subject != "7.0" {
		t.Errorf("cancel of a missing job %+v", evs[2])
	}
	if evs[3].Reason != "internal" || evs[3].Error != "schedd down" {
		t.Errorf("cancel that failed %+v", evs[3])
	}
}

// fakeCreds mints the token it holds.
type fakeCreds struct {
	tok string
	err error
}

func (f *fakeCreds) UserToken(context.Context, string) (string, error) { return f.tok, f.err }
func (f *fakeCreds) ServiceToken(context.Context) (string, error)      { return "service", nil }

func jwt(t *testing.T, jti string) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{"jti": jti, "exp": 1_800_000_600, "sub": "alice"})
	if err != nil {
		t.Fatal(err)
	}
	return "eyJhbGciOiJSUzI1NiJ9." + base64.RawURLEncoding.EncodeToString(b) + ".c2ln"
}

func TestCredentials(t *testing.T) {
	c := &clock{t: time.Unix(1_800_000_000, 0)}
	r, j := newRecorder(c)
	f := &fakeCreds{tok: jwt(t, "one")}
	creds := r.Credentials(f, "https://iri.example.org/issuer")
	ctx := context.Background()
	for range 3 {
		if _, err := creds.UserToken(ctx, "alice"); err != nil {
			t.Fatal(err)
		}
	}
	_, _ = creds.ServiceToken(ctx)
	f.tok = jwt(t, "two")
	_, _ = creds.UserToken(ctx, "alice")
	f.err = errors.New("keystore sealed")
	_, _ = creds.UserToken(ctx, "bob")

	evs := j.events()
	if len(evs) != 3 {
		t.Fatalf("%d events, want one per new token and one failure: %+v", len(evs), evs)
	}
	if evs[0].Type != audit.AppTokenIssued || evs[0].Actor != "alice" || evs[0].Details["Jti"] != "one" ||
		evs[0].Details["Expires"] != int64(1_800_000_600) || evs[0].Details["Kind"] != "iri_scitoken" {
		t.Errorf("first %+v", evs[0])
	}
	if evs[1].Details["Jti"] != "two" {
		t.Errorf("second %+v", evs[1])
	}
	if evs[2].Outcome != audit.OutcomeFailure || evs[2].Reason != "mint_failed" || evs[2].Actor != "bob" {
		t.Errorf("failure %+v", evs[2])
	}
	for _, e := range evs {
		if strings.Contains(fmt.Sprint(e), "eyJ") {
			t.Errorf("a token was recorded: %+v", e)
		}
	}
}
