package config

import (
	"strings"
	"time"

	"github.com/bbockelm/htcondor-iri/account/allocation"
)

// Allocations configures allocation tracking and enforcement
// (IRI_ALLOCATION_*), used with IRI_ACCOUNT_SOURCE = htcondor.
type Allocations struct {
	// Enforcement (IRI_ALLOCATION_ENFORCEMENT) is what an IRI job
	// submission that asks for more than its project has left gets:
	// warn (the default; the job is accepted with a warning in its
	// status meta_data and a log line), deny (403) or none.
	Enforcement string
	// Overdraft (IRI_ALLOCATION_OVERDRAFT) is how far a project may go
	// beyond its allocation: node-hours ("50") or a percentage of the
	// allocation ("10%"). Default 0.
	Overdraft        float64
	OverdraftPercent float64
	// HoldIdleJobs (IRI_ALLOCATION_HOLD_IDLE_JOBS, default false): after
	// each reconciler pass, idle jobs submitted through the API that what
	// their project has left does not cover are held, and released once it
	// does. Jobs submitted any other way are never held or released.
	HoldIdleJobs bool
	// ReconcileInterval (IRI_ALLOCATION_RECONCILE_INTERVAL, seconds,
	// default 300) is the time between reconciler passes.
	ReconcileInterval time.Duration
	// ReconcilePageSize (IRI_ALLOCATION_RECONCILE_PAGE_SIZE, default 500)
	// is the history records one read and one ledger write hold, and
	// ReconcileMaxPages (IRI_ALLOCATION_RECONCILE_MAX_PAGES, default 200)
	// the pages one pass reads at most.
	ReconcilePageSize int
	ReconcileMaxPages int
	// FallbackWindow (IRI_ALLOCATION_RECONCILE_FALLBACK_WINDOW, seconds,
	// default 86400) is how far back the history is read by time when
	// htcondordb's history log no longer holds the reconciler's position.
	FallbackWindow time.Duration
	// DepartedTTL (IRI_ALLOCATION_DEPARTED_TTL, seconds, default 604800)
	// is how long a job that left the queue may be missing from the
	// history before it is charged from its last queue snapshot.
	DepartedTTL time.Duration
}

func (r *reader) allocationConfig() Allocations {
	a := Allocations{}
	a.Enforcement = strings.ToLower(r.str("IRI_ALLOCATION_ENFORCEMENT", allocation.ModeWarn))
	if !contains([]string{allocation.ModeNone, allocation.ModeWarn, allocation.ModeDeny}, a.Enforcement) {
		r.errf("IRI_ALLOCATION_ENFORCEMENT", "must be none, warn or deny, not %q", a.Enforcement)
	}
	var err error
	if a.Overdraft, a.OverdraftPercent, err = allocation.ParseOverdraft(r.str("IRI_ALLOCATION_OVERDRAFT", "")); err != nil {
		r.errf("IRI_ALLOCATION_OVERDRAFT", "%v", err)
	}
	a.HoldIdleJobs = r.boolean("IRI_ALLOCATION_HOLD_IDLE_JOBS", false)
	a.ReconcileInterval = r.seconds("IRI_ALLOCATION_RECONCILE_INTERVAL", 300)
	a.ReconcilePageSize = int(r.positive("IRI_ALLOCATION_RECONCILE_PAGE_SIZE", 500))
	a.ReconcileMaxPages = int(r.positive("IRI_ALLOCATION_RECONCILE_MAX_PAGES", 200))
	a.FallbackWindow = r.seconds("IRI_ALLOCATION_RECONCILE_FALLBACK_WINDOW", 86400)
	a.DepartedTTL = r.seconds("IRI_ALLOCATION_DEPARTED_TTL", 604800)
	return a
}

// Policy is the allocation policy these settings and the accounting
// knobs describe.
func (c *Config) Policy() allocation.Policy {
	return allocation.Policy{
		Mode:             c.Allocations.Enforcement,
		Overdraft:        c.Allocations.Overdraft,
		OverdraftPercent: c.Allocations.OverdraftPercent,
		Rule:             allocation.Rule{Attribute: c.AccountAttribute, CoresPerNode: c.AccountCoresPerNode},
	}
}
