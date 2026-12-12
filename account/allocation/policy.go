package allocation

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Enforcement modes (IRI_ALLOCATION_ENFORCEMENT).
const (
	ModeNone = "none"
	ModeWarn = "warn"
	ModeDeny = "deny"
)

// Policy is what happens to a job that asks for more than its project
// has left.
type Policy struct {
	// Mode is none, warn or deny.
	Mode string
	// Overdraft is node-hours a project may use beyond its allocation;
	// OverdraftPercent the same as a percentage of the allocation. Both
	// add up.
	Overdraft        float64
	OverdraftPercent float64
	Rule             Rule
}

// ParseOverdraft reads an overdraft: a number of node-hours ("50") or a
// percentage of the allocation ("10%").
func ParseOverdraft(v string) (hours, percent float64, err error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, 0, nil
	}
	pct := strings.HasSuffix(v, "%")
	f, err := strconv.ParseFloat(strings.TrimSpace(strings.TrimSuffix(v, "%")), 64)
	if err != nil || f < 0 || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, 0, fmt.Errorf("%q is not a non-negative number of node-hours or a percentage", v)
	}
	if pct {
		return 0, f, nil
	}
	return f, 0, nil
}

// Limit is the most a's project may use: the allocation plus the
// overdraft.
func (p Policy) Limit(a Allocation) float64 {
	return a.Amount + p.Overdraft + a.Amount*p.OverdraftPercent/100
}

// Request is a job being submitted or changed, as the policy sees it.
type Request struct {
	Project string
	// Seconds is the job's wall-time limit (attributes.duration); 0 for
	// none.
	Seconds int64
	// Cpus is the cores the job requests (0: one).
	Cpus int64
}

// Decision is the policy's answer for a Request.
type Decision struct {
	// Checked: the policy is not none and the job names a project. When
	// false the rest is empty and the job is allowed.
	Checked bool `json:"-"`
	Allow   bool `json:"-"`
	Warn    bool `json:"-"`
	// NoAllocation: the project has no allocation in force.
	NoAllocation bool    `json:"no_allocation,omitempty"`
	Message      string  `json:"message,omitempty"`
	AllocationID string  `json:"allocation_id,omitempty"`
	Allocation   float64 `json:"allocation"`
	Limit        float64 `json:"limit"`
	Used         float64 `json:"used"`
	Reserved     float64 `json:"reserved"`
	Remaining    float64 `json:"remaining"`
	// Cost is the node-hours the job may use, from its wall-time limit;
	// 0 when it has none.
	Cost float64 `json:"cost,omitempty"`
}

// Exceeds reports whether req asks for more than available node-hours:
// with a wall-time limit, when the most the job can use is more than
// what is available; without one, when nothing is.
func (p Policy) Exceeds(available float64, req Request) (cost float64, exceeds bool) {
	if req.Seconds > 0 {
		cost = p.Rule.NodeHours(float64(req.Seconds), float64(req.Cpus))
		return cost, cost > available
	}
	return 0, available <= 0
}

// Decide applies the policy to a job of a's project, which has used used
// node-hours and has reserved reserved more for its queued jobs. credit
// is node-hours of reserved that belong to the job itself (an update's
// current reservation), given back before the check.
func (p Policy) Decide(a Allocation, used, reserved, credit float64, req Request) Decision {
	if p.Mode == ModeNone || p.Mode == "" {
		return Decision{Allow: true}
	}
	limit := p.Limit(a)
	available := limit - used - reserved + credit
	d := Decision{
		Checked: true, Allow: true, AllocationID: a.ID, Allocation: Round(a.Amount),
		Limit: Round(limit), Used: Round(used), Reserved: Round(reserved - credit), Remaining: Round(available),
	}
	cost, exceeds := p.Exceeds(available, req)
	d.Cost = Round(cost)
	if !exceeds {
		return d
	}
	if req.Seconds > 0 {
		d.Message = fmt.Sprintf("project %s has %s node-hours left of its allocation (after %s reserved by its queued jobs), and this job may use %s (attributes.duration %d s)",
			a.Project, fmtHours(math.Max(available, 0)), fmtHours(reserved-credit), fmtHours(cost), req.Seconds)
	} else {
		d.Message = fmt.Sprintf("project %s has nothing left of its allocation (%s used and %s reserved of %s node-hours)",
			a.Project, fmtHours(used), fmtHours(reserved-credit), fmtHours(limit))
	}
	p.refuse(&d)
	return d
}

// refuse sets d's outcome for a job the policy does not admit.
func (p Policy) refuse(d *Decision) {
	if p.Mode == ModeDeny {
		d.Allow = false
	} else {
		d.Warn = true
	}
}

// NoAllocation is the policy's answer for a job of a project that has no
// allocation in force: refused under deny, warned under warn.
func (p Policy) NoAllocation(project string) Decision {
	if p.Mode == ModeNone || p.Mode == "" {
		return Decision{Allow: true}
	}
	d := Decision{Checked: true, Allow: true, NoAllocation: true,
		Message: fmt.Sprintf("project %s has no allocation in force", project)}
	p.refuse(&d)
	return d
}

// Checker decides submissions against the tables.
type Checker struct {
	Store  *Store
	Policy Policy
	// DefaultAmount, when positive, gives a project with no allocation
	// one of that many node-hours (IRI_ACCOUNT_DEFAULT_ALLOCATION).
	DefaultAmount float64
	Actor         string
}

// Check decides a new job.
func (c *Checker) Check(ctx context.Context, req Request) (Decision, error) {
	return c.decide(ctx, req, "")
}

// CheckUpdate decides a change to a queued job's duration or cores, from
// old to req. A change that asks for no more than before is allowed. The
// job's own reservation in the tables (under its ledger key, jobKey) is
// given back before the check.
func (c *Checker) CheckUpdate(ctx context.Context, old, req Request, jobKey string) (Decision, error) {
	if !c.Policy.increases(old, req) {
		return Decision{Allow: true}, nil
	}
	return c.decide(ctx, req, jobKey)
}

// increases reports whether req may use more than old: a longer or new
// wall-time limit, or more cores.
func (p Policy) increases(old, req Request) bool {
	oc, nc := max(old.Cpus, 1), max(req.Cpus, 1)
	switch {
	case req.Seconds == 0 && old.Seconds == 0:
		return nc > oc
	case req.Seconds == 0 || old.Seconds == 0:
		// Adding or dropping a limit: dropping one asks for more.
		return req.Seconds == 0
	}
	return p.Rule.NodeHours(float64(req.Seconds), float64(nc)) > p.Rule.NodeHours(float64(old.Seconds), float64(oc))
}

func (c *Checker) decide(ctx context.Context, req Request, jobKey string) (Decision, error) {
	if c.Policy.Mode == ModeNone || c.Policy.Mode == "" || req.Project == "" {
		return Decision{Allow: true}, nil
	}
	a, ok, err := c.Store.ActiveOrDefault(ctx, req.Project, c.DefaultAmount, c.Actor)
	if err != nil {
		return Decision{}, err
	}
	if !ok {
		return c.Policy.NoAllocation(req.Project), nil
	}
	u, err := c.Store.AllocationUsage(ctx, a, "")
	if err != nil {
		return Decision{}, err
	}
	credit := 0.0
	if jobKey != "" {
		if r, ok, err := c.Store.Accrual(ctx, jobKey); err != nil {
			return Decision{}, err
		} else if ok {
			credit = r.Reserved
		}
	}
	return c.Policy.Decide(a, u.NodeHours, u.Reserved, credit, req), nil
}

// ActiveOrDefault returns project's allocation in force now. A project
// that never had one is first given its Seed amount, or else
// defaultAmount node-hours when that is positive.
func (s *Store) ActiveOrDefault(ctx context.Context, project string, defaultAmount float64, actor string) (Allocation, bool, error) {
	if v, ok := s.Seed[project]; ok {
		return s.ensure(ctx, project, v, actor, "IRI_ACCOUNT_ALLOCATIONS")
	}
	if defaultAmount > 0 {
		return s.EnsureDefault(ctx, project, defaultAmount, actor)
	}
	return s.Active(ctx, project, s.now())
}

// ---- holding the jobs that do not fit ----

// HoldReasonPrefix starts the hold reason of every job the HoldEnforcer
// holds.
const HoldReasonPrefix = "htcondor-iri: project "

// HoldReason starts the hold reason of a job of project held because
// what the project has left does not cover it. The schedd adds
// " (by user <owner>)".
func HoldReason(project string) string {
	return HoldReasonPrefix + project + " has not enough of its allocation left for this job"
}

// Holder holds and releases a user's jobs at the schedd.
type Holder interface {
	// Hold holds owner's jobs matching constraint, acting as owner, and
	// returns how many it held.
	Hold(ctx context.Context, owner, constraint, reason string) (int, error)
	// Release releases them.
	Release(ctx context.Context, owner, constraint, reason string) (int, error)
}

// HoldEnforcer keeps each project's idle jobs submitted through the API
// (IriJob) to what its allocation covers; it never holds, releases or
// counts any other job. For a project with an allocation in force, it
// takes those idle jobs and the jobs it held, oldest first,
// and admits each that fits what is available (the limit, less usage,
// less what jobs held by their users reserve, less what the jobs admitted
// before it reserve): a job with a duration fits when its reservation
// does, one without when anything is available. It holds the idle jobs
// that do not fit and releases the held ones that do. Running jobs are
// left to finish. Jobs it held for a project with no allocation in force
// are released.
type HoldEnforcer struct {
	Store  *Store
	Mirror Mirror
	Holder Holder
	Policy Policy
	Logger *slog.Logger
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// queued is an idle or held job, as the enforcer sees it.
type queued struct {
	owner           string
	cluster, proc   int64
	qdate           int64
	reserve         float64
	idle, ours      bool
	heldByUser      bool
	project, reason string
}

// Enforce implements Enforcer.
func (h *HoldEnforcer) Enforce(ctx context.Context) error {
	now := time.Now()
	if h.Now != nil {
		now = h.Now()
	}
	log := h.Logger
	if log == nil {
		log = slog.Default()
	}
	attr := h.Policy.Rule.attr()
	allocs, err := h.Store.List(ctx, "", false)
	if err != nil {
		return err
	}
	ads, err := h.Mirror.Query(ctx, TableJobs,
		fmt.Sprintf("(JobStatus == 1 || JobStatus == 5) && %s isnt undefined && %s", attr, iriJobConstraint),
		[]string{attr, "Owner", "ClusterId", "ProcId", "QDate", "JobStatus", "HoldReason", "AllowedExecuteDuration", "RequestCpus", AttrIriJob, "IriTask"}, 0)
	if err != nil {
		return err
	}
	byProject := map[string][]queued{}
	for _, ad := range ads {
		// The constraint asked for API jobs only; never act on anything
		// else, whatever the mirror answered.
		if !IsIriJob(ad) {
			continue
		}
		st, _ := ad.EvaluateAttrInt("JobStatus")
		q := queued{owner: str(ad, "Owner"), project: str(ad, attr), idle: st == 1}
		q.cluster, _ = ad.EvaluateAttrInt("ClusterId")
		q.proc, _ = ad.EvaluateAttrInt("ProcId")
		q.qdate, _ = ad.EvaluateAttrInt("QDate")
		q.ours = st == 5 && strings.HasPrefix(str(ad, "HoldReason"), HoldReasonPrefix)
		q.heldByUser = st == 5 && !q.ours
		if dur := number(ad, "AllowedExecuteDuration"); dur > 0 {
			q.reserve = h.Policy.Rule.NodeHours(dur, number(ad, "RequestCpus"))
		}
		if q.owner == "" || q.project == "" {
			continue
		}
		k := strings.ToLower(q.project)
		byProject[k] = append(byProject[k], q)
	}

	var hold, release []queued
	var errs []error
	covered := map[string]bool{}
	for _, a := range allocs {
		if !a.ActiveAt(now) || covered[strings.ToLower(a.Project)] {
			continue
		}
		k := strings.ToLower(a.Project)
		covered[k] = true
		u, err := h.Store.AllocationUsage(ctx, a, "")
		if err != nil {
			errs = append(errs, err)
			continue
		}
		jobs := byProject[k]
		available := h.Policy.Limit(a) - u.NodeHours
		var cands []queued
		for _, q := range jobs {
			if q.heldByUser {
				available -= q.reserve
			} else {
				cands = append(cands, q)
			}
		}
		slices.SortFunc(cands, func(x, y queued) int {
			return cmp.Or(cmp.Compare(x.qdate, y.qdate), cmp.Compare(x.cluster, y.cluster), cmp.Compare(x.proc, y.proc))
		})
		for _, q := range cands {
			fits := available > 0
			if q.reserve > 0 {
				fits = q.reserve <= available
			}
			switch {
			case fits:
				available -= q.reserve
				if q.ours {
					release = append(release, q)
				}
			case q.idle:
				q.reason = HoldReason(a.Project)
				hold = append(hold, q)
			}
		}
	}
	for k, jobs := range byProject {
		if covered[k] {
			continue
		}
		for _, q := range jobs {
			if q.ours {
				release = append(release, q)
			}
		}
	}
	if n, err := h.act(ctx, hold, h.Holder.Hold); err != nil {
		errs = append(errs, err)
	} else if n > 0 {
		log.Info("held idle jobs that their project's allocation does not cover", "jobs", n)
	}
	if n, err := h.act(ctx, release, h.Holder.Release); err != nil {
		errs = append(errs, err)
	} else if n > 0 {
		log.Info("released jobs that their project's allocation covers again", "jobs", n)
	}
	return errors.Join(errs...)
}

// act holds or releases jobs, by owner and project.
func (h *HoldEnforcer) act(ctx context.Context, jobs []queued, do func(ctx context.Context, owner, constraint, reason string) (int, error)) (int, error) {
	type group struct{ owner, project string }
	groups := map[group][]queued{}
	for _, q := range jobs {
		g := group{q.owner, q.project}
		groups[g] = append(groups[g], q)
	}
	keys := make([]group, 0, len(groups))
	for g := range groups {
		keys = append(keys, g)
	}
	slices.SortFunc(keys, func(x, y group) int { return cmp.Or(cmp.Compare(x.owner, y.owner), cmp.Compare(x.project, y.project)) })
	total := 0
	var errs []error
	for _, g := range keys {
		var ids []string
		for _, q := range groups[g] {
			ids = append(ids, fmt.Sprintf("(ClusterId == %d && ProcId == %d)", q.cluster, q.proc))
		}
		reason := groups[g][0].reason
		if reason == "" {
			reason = "htcondor-iri: project " + g.project + " has node-hours for this job again"
		}
		// The schedd applies the action to API jobs only.
		n, err := do(ctx, g.owner, "Owner == "+quote(g.owner)+" && "+iriJobConstraint+" && ("+strings.Join(ids, " || ")+")", reason)
		total += n
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", g.owner, err))
		}
	}
	return total, errors.Join(errs...)
}
