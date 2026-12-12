// Package htcondor is the iri.Account source for IRI_ACCOUNT_SOURCE =
// htcondor: projects and usage come from the caller's jobs in the
// htcondordb mirror of the schedd's queue and history.
//
// What it reports:
//
//   - One capability, compute time on the deployment's compute resources,
//     in node-hours.
//   - Projects: every value of the accounting attribute (IRI_ACCOUNT_ATTRIBUTE,
//     default ProjectName) on the caller's jobs, queued or in history, plus
//     the project the caller's token named (an AmSC project context). Task
//     jobs (IriTask) are not counted.
//   - Project allocations: a project with a configured allocation
//     (IRI_ACCOUNT_ALLOCATIONS, else IRI_ACCOUNT_DEFAULT_ALLOCATION) has one,
//     on the compute capability. HTCondor schedules by fair share and keeps
//     no allocation of its own, so the allocation is the configured number;
//     a project without one has no allocations.
//   - Usage, in node-hours, is summed over the jobs in history that carry
//     the project, excluding task jobs: RemoteWallClockTime × RequestCpus /
//     3600 / IRI_ACCOUNT_CORES_PER_NODE when that is set, and otherwise
//     RemoteWallClockTime / 3600, counting each job as one node (a job
//     occupies one slot on one machine). A project allocation's usage is
//     every user's; a user allocation's is the caller's alone. Each entry's
//     attributes carry the core-hours, job-hours and job count behind it.
//   - User allocations: only the caller's own, never another user's.
package htcondor

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/google/uuid"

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
const UnitNodeHours = "urn:doe-iri:allocation:compute:node-hours"

// Mirror reads the htcondordb mirror.
type Mirror interface {
	// Query returns the rows of table matching constraint, projected to
	// attrs, at most limit of them.
	Query(ctx context.Context, table, constraint string, attrs []string, limit int) ([]*classad.ClassAd, error)
}

// Options configures New.
type Options struct {
	Mirror Mirror
	// Attribute is the job attribute naming the project (ProjectName).
	Attribute string
	// IDNamespace scopes the derived capability and allocation ids (the
	// facility id).
	IDNamespace string
	// ComputeDescription describes what the compute capability is time on.
	ComputeDescription string
	// CoresPerNode converts core-hours to node-hours; 0 counts each job as
	// one node.
	CoresPerNode int
	// Allocations are per-project allocations in node-hours, and
	// DefaultAllocation the allocation of any other project (0: none).
	Allocations       map[string]float64
	DefaultAllocation float64
	// HistoryLimit caps the history rows one computation reads. Default
	// 100000.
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
	if o.Mirror == nil {
		return nil, errors.New("account: Mirror is required")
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

// usage is the work of a set of history records.
type usage struct {
	CoreHours float64
	JobHours  float64
	Jobs      int
	Truncated bool
}

func (u *usage) add(ad *classad.ClassAd) {
	wall, ok := ad.EvaluateAttrNumber("RemoteWallClockTime")
	if !ok || wall < 0 || math.IsNaN(wall) || math.IsInf(wall, 0) {
		wall = 0
	}
	cpus, ok := ad.EvaluateAttrNumber("RequestCpus")
	if !ok || cpus < 1 || math.IsNaN(cpus) || math.IsInf(cpus, 0) {
		cpus = 1
	}
	u.CoreHours += wall * cpus / 3600
	u.JobHours += wall / 3600
	u.Jobs++
}

// nodeHours converts u to the allocation unit.
func (s *Source) nodeHours(u usage) float64 {
	if s.o.CoresPerNode > 0 {
		return round(u.CoreHours / float64(s.o.CoresPerNode))
	}
	return round(u.JobHours)
}

func round(f float64) float64 { return math.Round(f*1000) / 1000 }

func (s *Source) basis() string {
	if s.o.CoresPerNode > 0 {
		return fmt.Sprintf("sum of RemoteWallClockTime x RequestCpus over the jobs in history (jobs that have left the queue), in hours, divided by %d cores per node", s.o.CoresPerNode)
	}
	return "sum of RemoteWallClockTime over the jobs in history (jobs that have left the queue), in hours; each job counts as one node"
}

// userData is what the caller's own jobs say.
type userData struct {
	// projects maps each project to the latest time one of the caller's
	// jobs carrying it was submitted or finished.
	projects map[string]time.Time
	// usage is the caller's usage per project.
	usage map[string]usage
}

var (
	userAttrs = []string{"QDate", "CompletionDate", "EnteredHistoryTime", "RemoteWallClockTime", "RequestCpus"}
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

// user reads the caller's jobs: queued ones for project membership, those
// in history for membership and usage.
func (s *Source) user(ctx context.Context, localUser string) (userData, error) {
	return memo(s, "user\x00"+localUser, func() (userData, error) {
		attr := s.o.Attribute
		cons := fmt.Sprintf("Owner == %s && %s isnt undefined && IriTask =!= true", classad.Quote(localUser), attr)
		d := userData{projects: map[string]time.Time{}, usage: map[string]usage{}}
		note := func(ad *classad.ClassAd) (string, bool) {
			p, ok := ad.EvaluateAttrString(attr)
			if !ok || p == "" {
				return "", false
			}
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
			if p, ok := note(ad); ok {
				u := d.usage[p]
				u.add(ad)
				d.usage[p] = u
			}
		}
		if len(hist) >= s.o.HistoryLimit {
			for p, u := range d.usage {
				u.Truncated = true
				d.usage[p] = u
			}
		}
		return d, nil
	})
}

// projectUsage is every user's usage of project.
func (s *Source) projectUsage(ctx context.Context, project string) (usage, error) {
	return memo(s, "project\x00"+project, func() (usage, error) {
		cons := fmt.Sprintf("%s == %s && IriTask =!= true", s.o.Attribute, classad.Quote(project))
		hist, err := s.o.Mirror.Query(ctx, TableHistory, cons, []string{"RemoteWallClockTime", "RequestCpus"}, s.o.HistoryLimit)
		if err != nil {
			return usage{}, s.mirrorErr(err)
		}
		var u usage
		for _, ad := range hist {
			u.add(ad)
		}
		u.Truncated = len(hist) >= s.o.HistoryLimit
		return u, nil
	})
}

// Projects implements iri.Account.
func (s *Source) Projects(ctx context.Context, p principal.Principal) ([]api.Project, error) {
	d, err := s.user(ctx, p.LocalUser)
	if err != nil {
		return nil, err
	}
	projects := maps.Clone(d.projects)
	if p.Project != "" {
		if _, ok := projects[p.Project]; !ok {
			projects[p.Project] = time.Time{}
		}
	}
	out := make([]api.Project, 0, len(projects))
	for _, name := range slices.Sorted(maps.Keys(projects)) {
		lm := projects[name]
		if lm.IsZero() {
			lm = s.started
		}
		desc := fmt.Sprintf("Jobs whose %s is %q.", s.o.Attribute, name)
		if _, fromJobs := d.projects[name]; !fromJobs {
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

// project checks that projectID is one of p's projects.
func (s *Source) project(ctx context.Context, p principal.Principal, projectID string) (userData, error) {
	d, err := s.user(ctx, p.LocalUser)
	if err != nil {
		return userData{}, err
	}
	if _, ok := d.projects[projectID]; !ok && projectID != p.Project {
		return userData{}, iri.NotFound("No project %q.", projectID)
	}
	return d, nil
}

func (s *Source) allocation(project string) float64 {
	if a, ok := s.o.Allocations[project]; ok {
		return a
	}
	return s.o.DefaultAllocation
}

func (s *Source) allocationID(project string) string {
	return s.derive("allocation", project, "compute")
}

func (s *Source) entry(alloc float64, u usage) api.AllocationEntry {
	attrs := map[string]any{
		"basis":      s.basis(),
		"core_hours": round(u.CoreHours),
		"job_hours":  round(u.JobHours),
		"jobs":       u.Jobs,
	}
	if u.Truncated {
		attrs["truncated"] = true
	}
	return api.AllocationEntry{
		Allocation: alloc,
		Usage:      s.nodeHours(u),
		Unit:       UnitNodeHours,
		Attributes: &attrs,
	}
}

// ProjectAllocations implements iri.Account.
func (s *Source) ProjectAllocations(ctx context.Context, p principal.Principal, projectID string) ([]iri.ProjectAllocation, error) {
	if _, err := s.project(ctx, p, projectID); err != nil {
		return nil, err
	}
	alloc := s.allocation(projectID)
	if alloc <= 0 {
		return []iri.ProjectAllocation{}, nil
	}
	u, err := s.projectUsage(ctx, projectID)
	if err != nil {
		return nil, err
	}
	return []iri.ProjectAllocation{{
		Allocation: api.ProjectAllocation{
			Id:      s.allocationID(projectID),
			Entries: []api.AllocationEntry{s.entry(alloc, u)},
		},
		CapabilityID: s.capID,
	}}, nil
}

// UserAllocations implements iri.Account.
func (s *Source) UserAllocations(ctx context.Context, p principal.Principal, projectID, projectAllocationID string) ([]api.UserAllocation, error) {
	d, err := s.project(ctx, p, projectID)
	if err != nil {
		return nil, err
	}
	alloc := s.allocation(projectID)
	if alloc <= 0 || projectAllocationID != s.allocationID(projectID) {
		return nil, iri.NotFound("No project allocation %q.", projectAllocationID)
	}
	return []api.UserAllocation{{
		Id:      s.derive("user-allocation", projectID, "compute", p.LocalUser),
		UserId:  p.LocalUser,
		Entries: []api.AllocationEntry{s.entry(alloc, d.usage[projectID])},
	}}, nil
}
