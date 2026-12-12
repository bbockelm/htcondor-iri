package apcompute

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/bbockelm/htcondor-iri/account/allocation"
	"github.com/bbockelm/htcondor-iri/principal"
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
	e.opt.Allocation, e.opt.AllocationUpdate, e.opt.AllocationMode = c.Check, c.CheckUpdate, mode
	// "other" is one of alice's projects with no allocation.
	e.opt.Projects = func(context.Context, principal.Principal) ([]string, error) {
		return []string{"interactive", "other"}, nil
	}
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

func TestSubmitNoAllocation(t *testing.T) {
	ctx := context.Background()
	for _, mode := range []string{allocation.ModeDeny, allocation.ModeWarn, allocation.ModeNone} {
		e, _, _ := allocationEnv(t, mode)
		spec := echoSpec("other")
		spec.Attributes.Account = ptr("other")
		r, err := e.b.Submit(ctx, alice, resID, spec, "")
		switch mode {
		case allocation.ModeDeny:
			ie := wantStatus(t, err, http.StatusForbidden)
			if ie.Title != "No allocation" || !strings.Contains(ie.Detail, "project other has no allocation in force") {
				t.Errorf("deny: problem %q %q", ie.Title, ie.Detail)
			}
			if e.f.submits != 0 {
				t.Errorf("deny: %d jobs submitted", e.f.submits)
			}
		case allocation.ModeWarn:
			if err != nil {
				t.Fatalf("warn: %v", err)
			}
			if msg, _ := (*r.Job.Status.MetaData)["allocation_warning"].(string); !strings.Contains(msg, "no allocation") {
				t.Errorf("warn: meta_data %v", *r.Job.Status.MetaData)
			}
		case allocation.ModeNone:
			if err != nil {
				t.Fatalf("none: %v", err)
			}
			if _, warned := (*r.Job.Status.MetaData)["allocation_warning"]; warned {
				t.Errorf("none: warned %v", *r.Job.Status.MetaData)
			}
		}
	}
}

func TestUpdateAllocation(t *testing.T) {
	ctx := context.Background()
	e, s, _ := allocationEnv(t, allocation.ModeDeny)
	e.submit(t, alice, echoSpec("a"), "") // 600 s: 101.0
	update := func(seconds int) error {
		spec := echoSpec("a")
		spec.Attributes.Duration = ptr(seconds)
		_, err := e.b.Update(ctx, alice, resID, "101.0", spec, "")
		return err
	}
	duration := func() int64 {
		ad, _ := e.f.find("101.0")
		v, _ := ad.EvaluateAttrInt("AllowedExecuteDuration")
		return v
	}
	// 1 node-hour left: 20 min fits, 2 h does not and changes nothing.
	if err := update(1200); err != nil {
		t.Fatalf("1200 s: %v", err)
	}
	ie := wantStatus(t, update(7200), http.StatusForbidden)
	if !strings.Contains(ie.Detail, "may use 2") || duration() != 1200 {
		t.Errorf("7200 s: %q, duration %d", ie.Detail, duration())
	}
	// Used up: a shorter duration is still allowed, a longer one not.
	if _, err := s.Adjust(ctx, "interactive", 1, "root", "used up"); err != nil {
		t.Fatal(err)
	}
	if err := update(300); err != nil || duration() != 300 {
		t.Errorf("shorter: %v, duration %d", err, duration())
	}
	_ = wantStatus(t, update(600), http.StatusForbidden)

	// Under warn the change is made, with the warning in meta_data.
	e.opt.AllocationMode = allocation.ModeWarn
	c := &allocation.Checker{Store: s, Policy: allocation.Policy{Mode: allocation.ModeWarn}}
	e.opt.AllocationUpdate = c.CheckUpdate
	e.b = e.restart(t)
	spec := echoSpec("a")
	spec.Attributes.Duration = ptr(3600)
	r, err := e.b.Update(ctx, alice, resID, "101.0", spec, "")
	if err != nil || duration() != 3600 {
		t.Fatalf("warn: %v, duration %d", err, duration())
	}
	if msg, _ := (*r.Job.Status.MetaData)["allocation_warning"].(string); !strings.Contains(msg, "interactive") {
		t.Errorf("warn: meta_data %v", *r.Job.Status.MetaData)
	}
}

// The update check is given the job's ledger key, so that its own
// reservation can be given back, and its current duration and cores.
func TestUpdateAllocationArguments(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	var gotOld, gotNew allocation.Request
	var gotKey string
	e.opt.AllocationUpdate = func(_ context.Context, old, req allocation.Request, key string) (allocation.Decision, error) {
		gotOld, gotNew, gotKey = old, req, key
		return allocation.Decision{Allow: true}, nil
	}
	e.opt.AllocationMode = allocation.ModeDeny
	e.b = e.restart(t)
	e.submit(t, alice, echoSpec("a"), "")
	ad, _ := e.f.find("101.0")
	want, _ := allocation.JobKey(ad)
	spec := echoSpec("a")
	spec.Attributes.Duration = ptr(1800)
	spec.Resources.CpuCoresPerProcess = ptr(2)
	if _, err := e.b.Update(ctx, alice, resID, "101.0", spec, ""); err != nil {
		t.Fatal(err)
	}
	if gotKey == "" || gotKey != want || gotOld.Project != "interactive" || gotOld.Seconds != 600 ||
		gotNew.Seconds != 1800 || gotNew.Cpus != 2 || gotNew.Project != "interactive" {
		t.Errorf("check got old %+v new %+v key %q (want %q)", gotOld, gotNew, gotKey, want)
	}
}
