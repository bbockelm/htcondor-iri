// Package htcondor is the iri.Account source for IRI_ACCOUNT_SOURCE =
// htcondor: the projects a user belongs to come from the administrator's
// project map and the user's token, and usage from the jobs in the
// htcondordb mirror of the schedd's queue and history.
//
// What it reports:
//
//   - One capability, compute time on the deployment's compute resources,
//     in node-hours.
//   - Projects: the caller's projects in the project map
//     (IRI_ACCOUNT_PROJECT_MAP), plus the project the caller's token named
//     (an AmSC project context). Never a value the caller merely set on
//     their own jobs: the accounting attribute (IRI_ACCOUNT_ATTRIBUTE,
//     default ProjectName) is the user's to set, at submit or with
//     condor_qedit. Project names are compared without regard to case, as
//     ClassAd string comparison and HTCondor's userMap() compare them.
//   - Project allocations come from htcondordb's iri_allocations table
//     (package allocation), managed with `htcondor-iri allocation`: the
//     project's allocation in force now, if any. With a DefaultAllocation, a
//     project that never had one is given one of that many node-hours the
//     first time it is read.
//   - Usage, in node-hours, comes from the usage ledger the allocation
//     reconciler keeps: the finished jobs charged to the project within
//     the allocation's window, adjustments, and the jobs in the queue so
//     far. Each entry's attributes also say what queued jobs reserve (their
//     declared duration at their size) and what remains after it. A project allocation's usage is every user's; a user
//     allocation's is the caller's alone. Each entry's attributes carry
//     the core-hours, job-hours and job counts behind it. A project's usage
//     counts any user's job that names it, so unless the access point
//     holds the attribute to the submitter's projects (a submit transform
//     or requirement using the same map), another user can add to it.
//   - User allocations: only the caller's own, never another user's.
package htcondor

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/google/uuid"

	"github.com/bbockelm/htcondor-iri/account/allocation"
	"github.com/bbockelm/htcondor-iri/api"
	"github.com/bbockelm/htcondor-iri/iri"
	"github.com/bbockelm/htcondor-iri/principal"
)

// Tables of htcondordb's ScheddSync mode.
const (
	TableJobs    = "jobs"
	TableHistory = "history"
)

// UnitNodeHours is the compute allocation unit.
const UnitNodeHours = allocation.UnitNodeHours

// Mirror reads the htcondordb mirror.
type Mirror interface {
	// Query returns the rows of table matching constraint, projected to
	// attrs, at most limit of them.
	Query(ctx context.Context, table, constraint string, attrs []string, limit int) ([]*classad.ClassAd, error)
}

// ProjectMap returns the projects a local user belongs to.
// *projectmap.Map satisfies it.
type ProjectMap interface {
	Projects(localUser string) ([]string, error)
}

// Options configures New.
type Options struct {
	Mirror Mirror
	// ProjectMap lists the projects each local user belongs to. nil: a
	// user's only project is the one their token names.
	ProjectMap ProjectMap
	// Attribute is the job attribute naming the project (ProjectName).
	Attribute string
	// IDNamespace scopes the derived capability and allocation ids (the
	// facility id).
	IDNamespace string
	// ComputeDescription describes what the compute capability is time on.
	ComputeDescription string
	// Allocations are the allocation tables; required.
	Allocations *allocation.Store
	// Policy gives each entry's limit (the allocation plus the overdraft)
	// and how usage is counted.
	Policy allocation.Policy
	// DefaultAllocation, when positive, is given to a project that never
	// had an allocation, in node-hours.
	DefaultAllocation float64
	// HistoryLimit caps the queue and history rows one read of a user's
	// projects takes. Default 100000.
	HistoryLimit int
	// CacheTTL is how long a computed answer is reused. Default 60 s.
	CacheTTL time.Duration
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// Source implements iri.Account. It is safe for concurrent use.
type Source struct {
	o       Options
	started time.Time
	capID   string

	mu    sync.Mutex
	cache map[string]cached
}

type cached struct {
	at  time.Time
	val any
}

var _ iri.Account = (*Source)(nil)

// New returns a Source.
func New(o Options) (*Source, error) {
	if o.Mirror == nil || o.Allocations == nil {
		return nil, errors.New("account: Mirror and Allocations are required")
	}
	if o.Attribute == "" {
		o.Attribute = "ProjectName"
	}
	if o.HistoryLimit <= 0 {
		o.HistoryLimit = 100000
	}
	if o.CacheTTL <= 0 {
		o.CacheTTL = time.Minute
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	s := &Source{o: o, started: o.Now().UTC().Truncate(time.Second), cache: map[string]cached{}}
	s.capID = s.derive("capability", "compute")
	return s, nil
}

func (s *Source) derive(parts ...string) string {
	name := "htcondor-iri/" + s.o.IDNamespace
	for _, p := range parts {
		name += "/" + p
	}
	return uuid.NewSHA1(uuid.NameSpaceURL, []byte(name)).String()
}

// Capabilities implements iri.Account.
func (s *Source) Capabilities(context.Context) ([]api.Capability, error) {
	name := "compute"
	desc := "Compute time"
	if s.o.ComputeDescription != "" {
		desc += " on " + s.o.ComputeDescription
	}
	desc += ", in node-hours."
	lm := s.started
	return []api.Capability{{
		Id:           s.capID,
		Name:         &name,
		Description:  &desc,
		LastModified: &lm,
		Units:        []string{UnitNodeHours},
	}}, nil
}

// userData is what the caller's own jobs say, by project name in lower
// case.
type userData struct {
	// projects maps each project to the latest time one of the caller's
	// jobs carrying it was submitted or finished.
	projects map[string]time.Time
}

var (
	userAttrs = []string{"QDate", "CompletionDate", "EnteredHistoryTime"}
)

// memo returns the cached value under key, or computes and caches it.
func memo[T any](s *Source, key string, compute func() (T, error)) (T, error) {
	now := s.o.Now()
	s.mu.Lock()
	if c, ok := s.cache[key]; ok && now.Sub(c.at) < s.o.CacheTTL {
		s.mu.Unlock()
		return c.val.(T), nil
	}
	s.mu.Unlock()
	v, err := compute()
	if err != nil {
		var zero T
		return zero, err
	}
	s.mu.Lock()
	s.cache[key] = cached{at: now, val: v}
	s.mu.Unlock()
	return v, nil
}

func (s *Source) mirrorErr(err error) error {
	e := iri.NewError(http.StatusServiceUnavailable, "Accounting data is temporarily unavailable.")
	e.Err = err
	return e
}

// user reads the caller's jobs, queued and in history, for when each
// project was last used.
func (s *Source) user(ctx context.Context, localUser string) (userData, error) {
	return memo(s, "user\x00"+localUser, func() (userData, error) {
		attr := s.o.Attribute
		cons := fmt.Sprintf("Owner == %s && %s isnt undefined && IriTask =!= true", classad.Quote(localUser), attr)
		d := userData{projects: map[string]time.Time{}}
		note := func(ad *classad.ClassAd) (string, bool) {
			p, ok := ad.EvaluateAttrString(attr)
			if !ok || p == "" {
				return "", false
			}
			p = strings.ToLower(p)
			t := d.projects[p]
			for _, a := range []string{"QDate", "CompletionDate", "EnteredHistoryTime"} {
				if v, ok := ad.EvaluateAttrInt(a); ok && v > 0 {
					if tv := time.Unix(v, 0).UTC(); tv.After(t) {
						t = tv
					}
				}
			}
			d.projects[p] = t
			return p, true
		}
		queued, err := s.o.Mirror.Query(ctx, TableJobs, cons, append([]string{attr}, userAttrs...), s.o.HistoryLimit)
		if err != nil {
			return userData{}, s.mirrorErr(err)
		}
		for _, ad := range queued {
			note(ad)
		}
		hist, err := s.o.Mirror.Query(ctx, TableHistory, cons, append([]string{attr}, userAttrs...), s.o.HistoryLimit)
		if err != nil {
			return userData{}, s.mirrorErr(err)
		}
		for _, ad := range hist {
			note(ad)
		}
		return d, nil
	})
}

// ProjectNames returns the projects p belongs to: those the project map
// lists for p's local user, then the one p's token names. It reads no
// jobs.
func (s *Source) ProjectNames(_ context.Context, p principal.Principal) ([]string, error) {
	var names []string
	if s.o.ProjectMap != nil {
		mapped, err := s.o.ProjectMap.Projects(p.LocalUser)
		if err != nil {
			e := iri.NewError(http.StatusServiceUnavailable, "Your projects cannot be read right now.")
			e.Err = err
			return nil, e
		}
		names = append(names, mapped...)
	}
	if p.Project != "" && !slices.ContainsFunc(names, func(n string) bool { return strings.EqualFold(n, p.Project) }) {
		names = append(names, p.Project)
	}
	return names, nil
}

// Projects implements iri.Account.
func (s *Source) Projects(ctx context.Context, p principal.Principal) ([]api.Project, error) {
	names, err := s.ProjectNames(ctx, p)
	if err != nil {
		return nil, err
	}
	if len(names) == 0 {
		return []api.Project{}, nil
	}
	d, err := s.user(ctx, p.LocalUser)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(names, strings.Compare)
	out := make([]api.Project, 0, len(names))
	for _, name := range names {
		lm := d.projects[strings.ToLower(name)]
		if lm.IsZero() {
			lm = s.started
		}
		desc := fmt.Sprintf("Jobs whose %s is %q.", s.o.Attribute, name)
		if strings.EqualFold(name, p.Project) {
			desc = fmt.Sprintf("The project your token names; jobs charged to it carry %s = %q.", s.o.Attribute, name)
		}
		out = append(out, api.Project{
			Id:           name,
			Name:         name,
			Description:  desc,
			LastModified: lm,
			UserIds:      []string{p.LocalUser},
		})
	}
	return out, nil
}

// project checks that projectID is one of p's projects and returns its
// spelling there.
func (s *Source) project(ctx context.Context, p principal.Principal, projectID string) (string, error) {
	names, err := s.ProjectNames(ctx, p)
	if err != nil {
		return "", err
	}
	i := slices.IndexFunc(names, func(n string) bool { return strings.EqualFold(n, projectID) })
	if i < 0 {
		return "", iri.NotFound("No project %q.", projectID)
	}
	return names[i], nil
}

// AllocationChecker is the submit-time allocation check over the same
// tables, policy and default allocation.
func (s *Source) AllocationChecker() *allocation.Checker {
	return &allocation.Checker{Store: s.o.Allocations, Policy: s.o.Policy, DefaultAmount: s.o.DefaultAllocation, Actor: "htcondor-iri"}
}

// allocation is project's allocation in force now, if any.
func (s *Source) allocation(ctx context.Context, project string) (allocation.Allocation, bool, error) {
	a, ok, err := s.o.Allocations.ActiveOrDefault(ctx, project, s.o.DefaultAllocation, "htcondor-iri")
	if err != nil {
		return a, false, s.mirrorErr(err)
	}
	return a, ok, nil
}

func (s *Source) entry(ctx context.Context, a allocation.Allocation, u allocation.Usage) api.AllocationEntry {
	limit := s.o.Policy.Limit(a)
	attrs := map[string]any{
		"basis":              s.o.Policy.Rule.Basis(),
		"core_hours":         allocation.Round(u.CoreHours),
		"job_hours":          allocation.Round(u.JobHours),
		"jobs":               u.Jobs,
		"running_jobs":       u.RunningJobs,
		"running_node_hours": allocation.Round(u.RunningNodeHours),
		"valid_from":         a.ValidFrom.Format(time.RFC3339),
		"reserved":           allocation.Round(u.Reserved),
		"reserved_jobs":      u.ReservedJobs,
		"limit":              allocation.Round(limit),
		"remaining":          allocation.Round(limit - u.Committed()),
	}
	if u.Adjustments != 0 {
		attrs["adjustments"] = allocation.Round(u.Adjustments)
	}
	if a.ValidUntil != nil {
		attrs["valid_until"] = a.ValidUntil.Format(time.RFC3339)
	}
	if cp, err := s.o.Allocations.Checkpoint(ctx); err == nil && !cp.LastPass.IsZero() {
		attrs["as_of"] = cp.LastPass.Format(time.RFC3339)
	}
	return api.AllocationEntry{
		Allocation: a.Amount,
		Usage:      allocation.Round(u.NodeHours),
		Unit:       UnitNodeHours,
		Attributes: &attrs,
	}
}

// ProjectAllocations implements iri.Account.
func (s *Source) ProjectAllocations(ctx context.Context, p principal.Principal, projectID string) ([]iri.ProjectAllocation, error) {
	projectID, err := s.project(ctx, p, projectID)
	if err != nil {
		return nil, err
	}
	a, ok, err := s.allocation(ctx, projectID)
	if err != nil || !ok {
		return []iri.ProjectAllocation{}, err
	}
	u, err := s.o.Allocations.AllocationUsage(ctx, a, "")
	if err != nil {
		return nil, s.mirrorErr(err)
	}
	return []iri.ProjectAllocation{{
		Allocation: api.ProjectAllocation{
			Id:      a.ID,
			Entries: []api.AllocationEntry{s.entry(ctx, a, u)},
		},
		CapabilityID: s.capID,
	}}, nil
}

// UserAllocations implements iri.Account.
func (s *Source) UserAllocations(ctx context.Context, p principal.Principal, projectID, projectAllocationID string) ([]api.UserAllocation, error) {
	projectID, err := s.project(ctx, p, projectID)
	if err != nil {
		return nil, err
	}
	a, ok, err := s.allocation(ctx, projectID)
	if err != nil {
		return nil, err
	}
	if !ok || projectAllocationID != a.ID {
		return nil, iri.NotFound("No project allocation %q.", projectAllocationID)
	}
	u, err := s.o.Allocations.AllocationUsage(ctx, a, p.LocalUser)
	if err != nil {
		return nil, s.mirrorErr(err)
	}
	return []api.UserAllocation{{
		Id:      s.derive("user-allocation", projectID, "compute", p.LocalUser),
		UserId:  p.LocalUser,
		Entries: []api.AllocationEntry{s.entry(ctx, a, u)},
	}}, nil
}
