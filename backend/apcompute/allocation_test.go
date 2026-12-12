package apcompute

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/bbockelm/htcondor-iri/account/allocation"
	"github.com/bbockelm/htcondor-iri/store"
)

// allocationEnv is an env whose project "interactive" has an allocation
// of 10 node-hours with 9 used.
func allocationEnv(t *testing.T, mode string) (*env, *allocation.Store, *store.Memory) {
	t.Helper()
	e := newEnv(t)
	db := store.NewMemory()
	s := allocation.NewStore(db, "fac")
	ctx := context.Background()
	if _, err := s.Create(ctx, allocation.Allocation{Project: "interactive", Amount: 10, ValidFrom: time.Unix(0, 0)}, "root", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Adjust(ctx, "interactive", 9, "root", "used"); err != nil {
		t.Fatal(err)
	}
	c := &allocation.Checker{Store: s, Policy: allocation.Policy{Mode: mode}}
	e.opt.Allocation, e.opt.AllocationMode = c.Check, mode
	e.b = e.restart(t)
	return e, s, db
}

func TestSubmitAllocationDeny(t *testing.T) {
	e, s, db := allocationEnv(t, allocation.ModeDeny)
	ctx := context.Background()
	// 600 s fits in the 1 node-hour left.
	r := e.submit(t, alice, echoSpec("fits"), "")
	if _, warned := (*r.Job.Status.MetaData)["allocation_warning"]; warned {
		t.Errorf("a job within the allocation was warned: %v", *r.Job.Status.MetaData)
	}
	// 2 h does not.
	spec := echoSpec("too long")
	spec.Attributes.Duration = ptr(7200)
	_, err := e.b.Submit(ctx, alice, resID, spec, "")
	ie := wantStatus(t, err, http.StatusForbidden)
	if !strings.Contains(ie.Detail, "interactive") || !strings.Contains(ie.Detail, "may use 2") {
		t.Errorf("detail %q", ie.Detail)
	}
	// Refused with a key too, and the key is not used up.
	_, err = e.b.Submit(ctx, alice, resID, spec, "k1")
	_ = wantStatus(t, err, http.StatusForbidden)
	// No duration: accepted while something is left.
	spec.Attributes.Duration = nil
	e.submit(t, alice, spec, "")
	// A job with no account is never checked.
	spec.Attributes.Account = nil
	spec.Attributes.Duration = ptr(1 << 20)
	e.submit(t, alice, spec, "")
	// Used up: a job without a duration is refused too.
	if _, err := s.Adjust(ctx, "interactive", 1, "root", "used up"); err != nil {
		t.Fatal(err)
	}
	spec = echoSpec("after")
	spec.Attributes.Duration = nil
	_, err = e.b.Submit(ctx, alice, resID, spec, "")
	_ = wantStatus(t, err, http.StatusForbidden)
	if n := e.f.submits; n != 3 {
		t.Errorf("%d jobs in the queue; want the 3 accepted", n)
	}
	// The tables cannot be read: 503 under deny.
	db.Fail = errors.New("htcondordb down")
	_, err = e.b.Submit(ctx, alice, resID, echoSpec("down"), "")
	_ = wantStatus(t, err, http.StatusServiceUnavailable)
}

func TestSubmitAllocationWarn(t *testing.T) {
	e, _, db := allocationEnv(t, allocation.ModeWarn)
	spec := echoSpec("too long")
	spec.Attributes.Duration = ptr(7200)
	r := e.submit(t, alice, spec, "k2")
	meta := *r.Job.Status.MetaData
	msg, _ := meta["allocation_warning"].(string)
	detail, _ := meta["allocation"].(map[string]any)
	if !strings.Contains(msg, "interactive") || detail["remaining"] != 1.0 || detail["cost"] != 2.0 {
		t.Errorf("meta_data %v; want a warning with 1 remaining and a cost of 2", meta)
	}
	// Under warn, a failed check accepts the job.
	db.Fail = errors.New("htcondordb down")
	r = e.submit(t, alice, echoSpec("down"), "")
	if _, warned := (*r.Job.Status.MetaData)["allocation_warning"]; warned {
		t.Error("warning without a check")
	}
	if n := e.f.submits; n != 2 {
		t.Errorf("%d jobs; want 2", n)
	}
}
