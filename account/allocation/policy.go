package allocation

import (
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

// Request is a job being submitted, as the policy sees it.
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
	// Checked: the project has an allocation in force and the policy is
	// not none. When false the rest is empty and the job is allowed.
	Checked      bool    `json:"-"`
	Allow        bool    `json:"-"`
	Warn         bool    `json:"-"`
	Message      string  `json:"message,omitempty"`
	AllocationID string  `json:"allocation_id"`
	Allocation   float64 `json:"allocation"`
	Limit        float64 `json:"limit"`
	Used         float64 `json:"used"`
	Remaining    float64 `json:"remaining"`
	// Cost is the node-hours the job may use, from its wall-time limit;
	// 0 when it has none.
	Cost float64 `json:"cost,omitempty"`
}

// Exceeds reports whether req asks for more than remaining node-hours:
// with a wall-time limit, when the most the job can use is more than
// what is left; without one, when nothing is left.
func (p Policy) Exceeds(remaining float64, req Request) (cost float64, exceeds bool) {
	if req.Seconds > 0 {
		cost = p.Rule.NodeHours(float64(req.Seconds), float64(req.Cpus))
		return cost, cost > remaining
	}
	return 0, remaining <= 0
}

// Decide applies the policy to a job of a's project, which has used used
// node-hours.
func (p Policy) Decide(a Allocation, used float64, req Request) Decision {
	if p.Mode == ModeNone || p.Mode == "" {
		return Decision{Allow: true}
	}
	limit := p.Limit(a)
	d := Decision{
		Checked: true, Allow: true, AllocationID: a.ID, Allocation: Round(a.Amount),
		Limit: Round(limit), Used: Round(used), Remaining: Round(limit - used),
	}
	cost, exceeds := p.Exceeds(limit-used, req)
	d.Cost = Round(cost)
	if !exceeds {
		return d
	}
	if req.Seconds > 0 {
		d.Message = fmt.Sprintf("project %s has %s node-hours left of its allocation, and this job may use %s (attributes.duration %d s)",
			a.Project, fmtHours(math.Max(limit-used, 0)), fmtHours(cost), req.Seconds)
	} else {
		d.Message = fmt.Sprintf("project %s has used its allocation (%s of %s node-hours)", a.Project, fmtHours(used), fmtHours(limit))
	}
	if p.Mode == ModeDeny {
		d.Allow = false
	} else {
		d.Warn = true
	}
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

// Check decides req. A project with no allocation in force is not
// limited.
func (c *Checker) Check(ctx context.Context, req Request) (Decision, error) {
	if c.Policy.Mode == ModeNone || c.Policy.Mode == "" || req.Project == "" {
		return Decision{Allow: true}, nil
	}
	a, ok, err := c.Store.ActiveOrDefault(ctx, req.Project, c.DefaultAmount, c.Actor)
	if err != nil {
		return Decision{}, err
	}
	if !ok {
		return Decision{Allow: true}, nil
	}
	u, err := c.Store.AllocationUsage(ctx, a, "")
	if err != nil {
		return Decision{}, err
	}
	return c.Policy.Decide(a, u.NodeHours, req), nil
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

// ---- holding the jobs of projects that have used their allocation ----

// HoldReasonPrefix starts the hold reason of every job the HoldEnforcer
// holds.
const HoldReasonPrefix = "htcondor-iri: project "

// HoldReason starts the hold reason of a job of project held because the
// project has used its allocation. The schedd adds " (by user <owner>)".
func HoldReason(project string) string {
	return HoldReasonPrefix + project + " has used its allocation"
}

// Holder holds and releases a user's jobs at the schedd.
type Holder interface {
	// Hold holds owner's jobs matching constraint, acting as owner, and
	// returns how many it held.
	Hold(ctx context.Context, owner, constraint, reason string) (int, error)
	// Release releases them.
	Release(ctx context.Context, owner, constraint, reason string) (int, error)
}

// HoldEnforcer holds the idle jobs of every project that has used its
// allocation and overdraft, however they were submitted, and releases
// the jobs it held once the project has node-hours again (a new or larger
// allocation, a credit). Running jobs are left to finish.
type HoldEnforcer struct {
	Store  *Store
	Mirror Mirror
	Holder Holder
	Policy Policy
	Logger *slog.Logger
	// Now is the clock; nil means time.Now.
	Now func() time.Time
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
	exhausted := map[string]bool{}
	var errs []error
	for _, a := range allocs {
		if !a.ActiveAt(now) {
			continue
		}
		u, err := h.Store.AllocationUsage(ctx, a, "")
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if h.Policy.Limit(a)-u.NodeHours > 0 {
			continue
		}
		exhausted[strings.ToLower(a.Project)] = true
		cons := fmt.Sprintf("%s == %s && JobStatus == 1 && IriTask =!= true", attr, quote(a.Project))
		n, err := h.act(ctx, cons, HoldReason(a.Project), h.Holder.Hold)
		if err != nil {
			errs = append(errs, err)
		}
		if n > 0 {
			log.Info("held idle jobs of a project that has used its allocation", "project", a.Project, "jobs", n)
		}
	}
	// Release what was held for a project that has node-hours again, or
	// no allocation in force any more.
	held, err := h.Mirror.Query(ctx, TableJobs,
		fmt.Sprintf("JobStatus == 5 && regexp(%s, HoldReason)", quote("^"+regexpQuote(HoldReasonPrefix))),
		[]string{attr, "Owner", "HoldReason"}, 0)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	projects := map[string]string{}
	for _, ad := range held {
		p := str(ad, attr)
		if p != "" && !exhausted[strings.ToLower(p)] && strings.HasPrefix(str(ad, "HoldReason"), HoldReason(p)) {
			projects[strings.ToLower(p)] = p
		}
	}
	for _, key := range sortedKeys(projects) {
		p := projects[key]
		reason := HoldReason(p)
		cons := fmt.Sprintf("%s == %s && JobStatus == 5 && substr(HoldReason, 0, %d) =?= %s", attr, quote(p), len(reason), quote(reason))
		n, err := h.act(ctx, cons, "htcondor-iri: project "+p+" has node-hours again", h.Holder.Release)
		if err != nil {
			errs = append(errs, err)
		}
		if n > 0 {
			log.Info("released jobs of a project that has node-hours again", "project", p, "jobs", n)
		}
	}
	return errors.Join(errs...)
}

// act runs do for each owner of the jobs matching cons.
func (h *HoldEnforcer) act(ctx context.Context, cons, reason string, do func(ctx context.Context, owner, constraint, reason string) (int, error)) (int, error) {
	ads, err := h.Mirror.Query(ctx, TableJobs, cons, []string{"Owner"}, 0)
	if err != nil {
		return 0, err
	}
	var owners []string
	for _, ad := range ads {
		if o := str(ad, "Owner"); o != "" && !slices.Contains(owners, o) {
			owners = append(owners, o)
		}
	}
	slices.Sort(owners)
	total := 0
	var errs []error
	for _, o := range owners {
		n, err := do(ctx, o, cons+" && Owner == "+quote(o), reason)
		total += n
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", o, err))
		}
	}
	return total, errors.Join(errs...)
}

func regexpQuote(s string) string {
	var b strings.Builder
	for _, r := range s {
		if strings.ContainsRune(`\.+*?()|[]{}^$`, r) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}
