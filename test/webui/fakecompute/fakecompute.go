// Package fakecompute is an in-memory iri.Compute for the web interface's
// tests: jobs belong to the principal that submitted them, run for a
// moment, and end as their JobSpec says (/bin/sleep N runs N seconds,
// /bin/sh -c 'exit N' exits N). Ads renders them as job ads for a mirror
// stand-in. For tests only.
package fakecompute

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bbockelm/htcondor-iri/api"
	"github.com/bbockelm/htcondor-iri/backend/jobspec"
	"github.com/bbockelm/htcondor-iri/iri"
	"github.com/bbockelm/htcondor-iri/principal"
)

// NoAllocation is the project whose jobs are refused as a deny policy
// refuses a project with no allocation.
const NoAllocation = "no-allocation"

// Job is one submitted job.
type Job struct {
	ID       string
	Owner    string
	Resource string
	Spec     api.JobSpec
	Test     bool
	Start    time.Time
	Canceled bool
	// CanceledAt is when Cancel ran.
	CanceledAt time.Time
}

// Compute is the fake backend.
type Compute struct {
	mu   sync.Mutex
	jobs []*Job
	next int
	Now  func() time.Time
}

// New returns an empty Compute whose cluster ids start at first.
func New(first int) *Compute { return &Compute{next: first, Now: time.Now} }

// Jobs returns a copy of the jobs submitted so far.
func (c *Compute) Jobs() []Job {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]Job, 0, len(c.jobs))
	for _, j := range c.jobs {
		out = append(out, *j)
	}
	return out
}

func (c *Compute) Submit(ctx context.Context, p principal.Principal, resourceID string, spec api.JobSpec, _ string) (iri.JobResult, error) {
	if spec.Attributes != nil && spec.Attributes.Account != nil && *spec.Attributes.Account == NoAllocation {
		e := iri.NewError(403, "Allocation: project %s has no allocation for this resource.", NoAllocation)
		e.Title = "No allocation"
		return iri.JobResult{}, e
	}
	if spec.Resources != nil && spec.Resources.NodeCount != nil && *spec.Resources.NodeCount > 1 {
		return iri.JobResult{}, iri.NotImplemented("resources.node_count", "jobs here run on one node; node_count must be 1")
	}
	c.mu.Lock()
	j := &Job{ID: strconv.Itoa(c.next) + ".0", Owner: p.LocalUser, Resource: resourceID, Spec: spec, Test: iri.IsTestJob(ctx), Start: c.Now()}
	c.next++
	c.jobs = append(c.jobs, j)
	c.mu.Unlock()
	return iri.JobResult{Job: c.view(j)}, nil
}

func (c *Compute) find(p principal.Principal, resourceID, jobID string) (*Job, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, j := range c.jobs {
		if j.ID == jobID && j.Owner == p.LocalUser && j.Resource == resourceID {
			return j, nil
		}
	}
	return nil, iri.NotFound("No job %s.", jobID)
}

func (c *Compute) Get(_ context.Context, p principal.Principal, resourceID, jobID string, _ iri.JobQuery) (api.Job, error) {
	j, err := c.find(p, resourceID, jobID)
	if err != nil {
		return api.Job{}, err
	}
	return c.view(j), nil
}

func (c *Compute) List(_ context.Context, p principal.Principal, resourceID string, _ iri.JobQuery, _ iri.Page, _ map[string]any) ([]api.Job, error) {
	c.mu.Lock()
	var mine []*Job
	for _, j := range c.jobs {
		if j.Owner == p.LocalUser && j.Resource == resourceID {
			mine = append(mine, j)
		}
	}
	c.mu.Unlock()
	out := []api.Job{}
	for _, j := range mine {
		out = append(out, c.view(j))
	}
	return out, nil
}

func (c *Compute) Update(context.Context, principal.Principal, string, string, api.JobSpec, string) (iri.JobResult, error) {
	return iri.JobResult{}, iri.NotImplemented("", "updates are not supported here")
}

func (c *Compute) Cancel(_ context.Context, p principal.Principal, resourceID, jobID string) error {
	j, err := c.find(p, resourceID, jobID)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if st, _, _ := c.state(j); st == api.JobStateCompleted || st == api.JobStateFailed {
		return iri.Conflict(0, "Job %s has finished.", jobID)
	}
	j.Canceled = true
	j.CanceledAt = c.Now()
	return nil
}

// state is where j is now: queued for its first second, then running
// for its sleep, then done.
func (c *Compute) state(j *Job) (api.JobState, int, bool) {
	st, exit, done, _ := c.stateAt(j)
	return st, exit, done
}

// stateAt is state and when j entered it.
func (c *Compute) stateAt(j *Job) (api.JobState, int, bool, time.Time) {
	if j.Canceled {
		return api.JobStateCanceled, 0, true, j.CanceledAt
	}
	args := []string{}
	if j.Spec.Arguments != nil {
		args = *j.Spec.Arguments
	}
	run, exit := time.Second, 0
	exe := ""
	if j.Spec.Executable != nil {
		exe = *j.Spec.Executable
	}
	switch {
	case exe == "/bin/sleep" && len(args) == 1:
		n, _ := strconv.Atoi(args[0])
		run = time.Duration(n) * time.Second
	case exe == "/bin/sh" && len(args) == 2 && strings.HasPrefix(args[1], "exit "):
		exit, _ = strconv.Atoi(strings.TrimPrefix(args[1], "exit "))
	}
	since := c.Now().Sub(j.Start)
	end := j.Start.Add(time.Second + run)
	switch {
	case since < time.Second:
		return api.JobStateQueued, 0, false, j.Start
	case since < time.Second+run:
		return api.JobStateActive, 0, false, j.Start.Add(time.Second)
	case exit != 0:
		return api.JobStateFailed, exit, true, end
	}
	return api.JobStateCompleted, 0, true, end
}

func (c *Compute) view(j *Job) api.Job {
	st, exit, done := c.state(j)
	status := &api.JobStatus{State: st}
	if done && !j.Canceled {
		status.ExitCode = &exit
	}
	spec := j.Spec
	return api.Job{Id: j.ID, Status: status, JobSpec: &spec}
}

// Ads renders the jobs as job ads: those still running for the queue
// ("jobs"), the others for history.
func (c *Compute) Ads(table string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, j := range c.jobs {
		st, exit, done, at := c.stateAt(j)
		if done != (table == "history") {
			continue
		}
		cluster := strings.TrimSuffix(j.ID, ".0")
		status := map[api.JobState]int{api.JobStateQueued: 1, api.JobStateActive: 2, api.JobStateCanceled: 3, api.JobStateCompleted: 4, api.JobStateFailed: 4}[st]
		lines := []string{
			"ClusterId = " + cluster, "ProcId = 0", fmt.Sprintf("Owner = %q", j.Owner),
			jobspec.AttrIriJob + " = true", fmt.Sprintf("%s = %q", jobspec.AttrIriResource, j.Resource),
			"JobStatus = " + strconv.Itoa(status), "QDate = " + strconv.FormatInt(j.Start.Unix(), 10),
			"EnteredCurrentStatus = " + strconv.FormatInt(at.Unix(), 10),
			fmt.Sprintf("%s = %q", jobspec.AttrIriJobSpec, jobspec.EncodeSpec(j.Spec)),
		}
		if j.Spec.Name != nil {
			lines = append(lines, fmt.Sprintf("JobBatchName = %q", *j.Spec.Name))
		}
		if done {
			lines = append(lines, "ExitCode = "+strconv.Itoa(exit), "CompletionDate = "+strconv.FormatInt(at.Unix(), 10))
		}
		if j.Test {
			lines = append(lines, jobspec.AttrIriTestJob+" = true")
		}
		out = append(out, strings.Join(lines, "\n"))
	}
	slices.Reverse(out)
	return out
}

// Account is an iri.Account whose users each have a project of their own,
// <user>-project, and the project NoAllocation.
type Account struct{}

func (Account) Capabilities(context.Context) ([]api.Capability, error) {
	return []api.Capability{}, nil
}

func (Account) Projects(_ context.Context, p principal.Principal) ([]api.Project, error) {
	return []api.Project{
		{Id: p.LocalUser + "-project", Name: p.LocalUser + "-project", UserIds: []string{p.LocalUser}},
		{Id: NoAllocation, Name: NoAllocation, UserIds: []string{p.LocalUser}},
	}, nil
}

func (Account) ProjectAllocations(context.Context, principal.Principal, string) ([]iri.ProjectAllocation, error) {
	return []iri.ProjectAllocation{}, nil
}

func (Account) UserAllocations(context.Context, principal.Principal, string, string) ([]api.UserAllocation, error) {
	return []api.UserAllocation{}, nil
}
