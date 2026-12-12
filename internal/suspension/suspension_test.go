package suspension

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/audit"

	"github.com/bbockelm/htcondor-iri/account/directory"
	"github.com/bbockelm/htcondor-iri/identity"
)

type backend struct {
	disabled map[string]string
	fail     error
}

func (b *backend) Name() string { return "test" }
func (b *backend) Bulk() bool   { return true }
func (b *backend) Disabled(context.Context) (map[string]string, error) {
	return b.disabled, b.fail
}
func (b *backend) Lookup(context.Context, string) (directory.Record, error) {
	return directory.Record{}, b.fail
}

// TestGuard: a suspended account is a 403 account-suspended problem with
// the reason, recorded at most once a minute; an unknown standing is a
// 503 with Retry-After; linking sees ErrSuspendedAccount; a guard
// without a checker accepts everyone.
func TestGuard(t *testing.T) {
	now := time.Unix(1800000000, 0)
	b := &backend{disabled: map[string]string{"bob": "Account review"}}
	c, err := directory.New(directory.Options{Backend: b, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	var evs []audit.AppEvent
	g := &Guard{Checker: c, Host: "ap.example.org", Record: func(_ context.Context, e audit.AppEvent) { evs = append(evs, e) }}
	ctx := context.Background()
	if r := g.Check(ctx, "alice"); r != nil {
		t.Errorf("alice: %+v", r)
	}
	r := g.Check(ctx, "bob")
	if r == nil || r.Status != http.StatusForbidden || r.Code != "suspended" || r.Detail != "The account bob is suspended on ap.example.org: Account review" {
		t.Fatalf("bob: %+v", r)
	}
	if p := r.Problem(); p.Status != http.StatusForbidden || p.Problem != ProblemSuspended {
		t.Errorf("problem %+v", p)
	}
	g.Check(ctx, "bob")
	if len(evs) != 1 || evs[0].Type != AuditRefused || evs[0].Reason != ReasonSuspended || evs[0].Actor != "bob" {
		t.Errorf("recorded %+v", evs)
	}
	if err := g.Standing(ctx, "bob"); !errors.Is(err, identity.ErrSuspendedAccount) {
		t.Errorf("standing: %v", err)
	}
	b.fail = errors.New("down")
	now = now.Add(time.Hour)
	r = g.Check(ctx, "alice")
	if r == nil || r.Status != http.StatusServiceUnavailable || r.Problem().Header.Get("Retry-After") != RetryAfter {
		t.Errorf("down: %+v", r)
	}
	if err := g.Standing(ctx, "alice"); err == nil || errors.Is(err, identity.ErrSuspendedAccount) {
		t.Errorf("standing while down: %v", err)
	}
	var off *Guard
	if off.Check(ctx, "bob") != nil || off.Standing(ctx, "bob") != nil || (&Guard{}).Check(ctx, "bob") != nil {
		t.Error("a guard without a checker refused")
	}
}

// TestHooks: a suspension ends sessions and streams and is recorded;
// at start it is recorded only when sessions ended; becoming active is
// recorded.
func TestHooks(t *testing.T) {
	var ended, closed []string
	var evs []audit.AppEvent
	sessions := 2
	h := Hooks{
		EndSessions:  func(u string) int { ended = append(ended, u); return sessions },
		CloseStreams: func(u string) { closed = append(closed, u) },
		Record:       func(_ context.Context, e audit.AppEvent) { evs = append(evs, e) },
	}.OnChange()
	h(directory.Change{User: "bob", Suspended: true, Reason: "r"})
	sessions = 0
	h(directory.Change{User: "carol", Suspended: true, Initial: true})
	h(directory.Change{User: "bob"})
	if len(ended) != 2 || len(closed) != 2 {
		t.Errorf("ended %v closed %v", ended, closed)
	}
	if len(evs) != 2 || evs[0].Type != AuditSuspended || evs[0].Subject != "bob" || evs[0].Reason != "r" || evs[1].Type != AuditUnsuspended {
		t.Errorf("recorded %+v", evs)
	}
}
