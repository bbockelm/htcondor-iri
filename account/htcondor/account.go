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
//   - Project allocations: a project with a configured allocation
//     (IRI_ACCOUNT_ALLOCATIONS, else IRI_ACCOUNT_DEFAULT_ALLOCATION) has one,
//     on the compute capability. HTCondor schedules by fair share and keeps
//     no allocation of its own, so the allocation is the configured number;
//     a project without one has no allocations.
//   - Usage, in node-hours, is summed over the jobs in history whose
//     accounting attribute is the project, excluding task jobs: RemoteWallClockTime × RequestCpus /
//     3600 / IRI_ACCOUNT_CORES_PER_NODE when that is set, and otherwise
//     RemoteWallClockTime / 3600, counting each job as one node (a job
//     occupies one slot on one machine). A project allocation's usage is
//     every user's; a user allocation's is the caller's alone. Each entry's
//     attributes carry the core-hours, job-hours and job count behind it.
//     A project's usage counts any user's job that names it, so unless
//     the access point holds the attribute to the submitter's projects
//     (a submit transform or requirement using the same map), another
//     user can add to it.
//   - User allocations: only the caller's own, never another user's.
package htcondor

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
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

// userData is what the caller's own jobs say, by project name in lower
// case.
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

// user reads the caller's jobs: queued ones for when each project was
// last used, those in history for that and for usage.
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
	return memo(s, "project\x00"+strings.ToLower(project), func() (usage, error) {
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
	projectID, err := s.project(ctx, p, projectID)
	if err != nil {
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
	projectID, err := s.project(ctx, p, projectID)
	if err != nil {
		return nil, err
	}
	alloc := s.allocation(projectID)
	if alloc <= 0 || projectAllocationID != s.allocationID(projectID) {
		return nil, iri.NotFound("No project allocation %q.", projectAllocationID)
	}
	d, err := s.user(ctx, p.LocalUser)
	if err != nil {
		return nil, err
	}
	return []api.UserAllocation{{
		Id:      s.derive("user-allocation", projectID, "compute", p.LocalUser),
		UserId:  p.LocalUser,
		Entries: []api.AllocationEntry{s.entry(alloc, d.usage[strings.ToLower(projectID)])},
	}}, nil
}
