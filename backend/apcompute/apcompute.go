// Package apcompute is the AP-mode iri.Compute: IRI jobs are HTCondor jobs
// in the access point's schedd, submitted and acted on as the caller's
// local account, and read from the schedd's htcondordb mirror.
//
// Reads (getJob, getJobs, and the lookups before cancel and update) go to
// the mirror, which holds the queue and the history, so polling clients
// put no load on the schedd. The live schedd answers only what the mirror
// cannot: a job submitted in the last moments that the mirror has not
// seen, and everything while the mirror is unreachable.
//
// historical=false still returns a job that finished within
// Options.RecentWindow, as a batch system keeps a finished job in its
// queue listing for a while. Clients poll with historical=false until a
// job ends, and must see how it ended: answering 404 the moment the job
// leaves the queue would make a failed job indistinguishable from a
// vanished one.
package apcompute

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/webapi/idempotency"
	"github.com/htcondor/golang-htcondor/webapi/ownerscope"

	"github.com/bbockelm/htcondor-iri/account/allocation"
	"github.com/bbockelm/htcondor-iri/api"
	"github.com/bbockelm/htcondor-iri/backend/jobspec"
	"github.com/bbockelm/htcondor-iri/internal/ratelimit"
	"github.com/bbockelm/htcondor-iri/iri"
	"github.com/bbockelm/htcondor-iri/principal"
)

// Options configures New.
type Options struct {
	// ResourceID is the one compute resource this backend serves.
	ResourceID string
	// Schedd and Mirror reach HTCondor (see FromConn). Mirror may be nil:
	// reads then go to the schedd, and keyed submissions are refused,
	// because the idempotency check cannot read the history.
	Schedd Schedd
	Mirror Mirror
	// AsUser returns a ctx that acts toward the schedd as a local user
	// (condor.Conn.AsUser).
	AsUser func(ctx context.Context, localUser string) (context.Context, error)
	// Translate is the JobSpec policy. ResourceID, User and Accounts are
	// filled in per request.
	Translate jobspec.Options
	// Projects returns the projects p may charge: attributes.account must
	// be one of them. It is called only for a spec that names an account.
	// nil: the one project p's token names, if any.
	Projects func(ctx context.Context, p principal.Principal) ([]string, error)
	// Allocation decides a new job charged to a project against what the
	// project has left (allocation.Checker.Check), and AllocationUpdate a
	// change to a queued job's duration or cores (Checker.CheckUpdate).
	// nil: no check. With AllocationMode deny, a refused job or change
	// answers 403 and a check that cannot be made 503; otherwise it is
	// accepted with a warning in the job's status meta_data.
	Allocation       func(ctx context.Context, req allocation.Request) (allocation.Decision, error)
	AllocationUpdate func(ctx context.Context, old, req allocation.Request, jobKey string) (allocation.Decision, error)
	AllocationMode   string
	// IdempotencyHistoryWindow bounds the idempotency guard's history
	// lookup (IRI_IDEMPOTENCY_HISTORY_WINDOW).
	IdempotencyHistoryWindow time.Duration
	// RecentWindow is how long a finished job still answers
	// historical=false (IRI_JOB_RECENT_WINDOW).
	RecentWindow time.Duration
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// Logger; nil means slog.Default().
	Logger *slog.Logger
}

// Backend implements iri.Compute for an access point.
type Backend struct {
	o     Options
	guard *idempotency.Guard
	log   *slog.Logger
}

var _ iri.Compute = (*Backend)(nil)

var errNoMirror = errors.New("no htcondordb")

// New returns the AP compute backend.
func New(o Options) (*Backend, error) {
	if o.Schedd == nil || o.AsUser == nil {
		return nil, errors.New("apcompute: Schedd and AsUser are required")
	}
	if o.ResourceID == "" {
		return nil, errors.New("apcompute: ResourceID is required")
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	b := &Backend{o: o, log: o.Logger}
	if b.log == nil {
		b.log = slog.Default()
	}
	// FULL: a keyed submission whose history check cannot complete is
	// refused (503), never accepted unchecked.
	b.guard = idempotency.NewGuard(idempotency.Config{
		Mode:          idempotency.ModeFull,
		HistoryWindow: o.IdempotencyHistoryWindow,
	}, guardLookups{b})
	return b, nil
}

// maxList bounds the rows read from each table for one listing.
const maxList = 5000

// Reasons recorded on the jobs the backend acts on.
const (
	reasonCancel   = "Canceled through the IRI API"
	reasonAbandon  = "htcondor-iri could not finish submitting the job"
	reasonFinished = "htcondor-iri finished submitting the job"
)

// ---- submit ----

// Submit implements iri.Compute.
func (b *Backend) Submit(ctx context.Context, p principal.Principal, resourceID string, spec api.JobSpec, key string) (iri.JobResult, error) {
	if err := b.resource(resourceID); err != nil {
		return iri.JobResult{}, err
	}
	opts, err := b.translateOptions(ctx, p, spec)
	if err != nil {
		return iri.JobResult{}, err
	}
	sub, err := jobspec.Translate(spec, opts)
	if err != nil {
		return iri.JobResult{}, err
	}
	uctx, err := b.asUser(ctx, p)
	if err != nil {
		return iri.JobResult{}, err
	}

	if key == "" {
		d, err := b.checkAllocation(ctx, p, sub)
		if err != nil {
			return iri.JobResult{}, err
		}
		cluster, err := b.submit(uctx, sub)
		if err != nil {
			return iri.JobResult{}, err
		}
		return iri.JobResult{Job: b.submitted(cluster, sub, d)}, nil
	}

	claim, file, err := b.guard.Begin(idempotency.WithKey(uctx, key), p.LocalUser, sub.File)
	if err != nil {
		return b.replay(ctx, uctx, p, err, sub.Hash)
	}
	defer claim.Abandon()
	// A replay above answers with the job already made; only a new job
	// is checked against the allocation.
	d, err := b.checkAllocation(ctx, p, sub)
	if err != nil {
		return iri.JobResult{}, err
	}
	sub.File = file
	cluster, err := b.submit(uctx, sub)
	if err != nil {
		return iri.JobResult{}, err
	}
	claim.Commit(cluster)
	return iri.JobResult{Job: b.submitted(cluster, sub, d), IdempotencyReply: "miss"}, nil
}

// checkAllocation applies the allocation policy to a new job. It returns
// the decision when the job is accepted with a warning, nil when it is
// accepted without one, and an error when it is refused.
func (b *Backend) checkAllocation(ctx context.Context, p principal.Principal, sub *jobspec.Submission) (*allocation.Decision, error) {
	if b.o.Allocation == nil || sub.Account == "" {
		return nil, nil
	}
	d, err := b.o.Allocation(ctx, allocation.Request{Project: sub.Account, Seconds: sub.Duration, Cpus: sub.Cpus})
	return b.allocationOutcome(p, sub.Account, d, err)
}

// allocationOutcome turns an allocation decision (or the failure to make
// one) into a refusal, a warning, or nothing.
func (b *Backend) allocationOutcome(p principal.Principal, project string, d allocation.Decision, err error) (*allocation.Decision, error) {
	if err != nil {
		if b.o.AllocationMode == allocation.ModeDeny {
			e := iri.Unavailable("Your project's allocation cannot be checked right now; retry later.")
			e.Err = err
			return nil, e
		}
		b.log.Warn("allocation check failed; accepting the job", "user", p.LocalUser, "project", project, "error", err)
		return nil, nil
	}
	switch {
	case !d.Allow:
		b.log.Info("job refused: allocation", "user", p.LocalUser, "project", project, "remaining", d.Remaining, "cost", d.Cost, "no_allocation", d.NoAllocation)
		e := iri.NewError(http.StatusForbidden, "Allocation: %s.", d.Message)
		e.Title = "Allocation exceeded"
		if d.NoAllocation {
			e.Title = "No allocation"
		}
		return nil, e
	case d.Warn:
		b.log.Info("job accepted over its allocation", "user", p.LocalUser, "project", project, "remaining", d.Remaining, "cost", d.Cost)
		return &d, nil
	}
	return nil, nil
}

// replay answers a submission the idempotency guard refused.
func (b *Backend) replay(ctx, uctx context.Context, p principal.Principal, err error, hash string) (iri.JobResult, error) {
	var dup *idempotency.DuplicateError
	var unv *idempotency.UnverifiableError
	var kerr *idempotency.KeyError
	switch {
	case errors.As(err, &dup):
		if dup.JobID == "" {
			return iri.JobResult{}, iri.Conflict(2*time.Second, "A request with this Idempotency-Key is still being processed; retry shortly.")
		}
		cluster, proc, ok := parseJobID(dup.JobID)
		if !ok {
			// A cluster ad's match names the cluster alone.
			c, cerr := strconv.Atoi(dup.JobID)
			if cerr != nil {
				return iri.JobResult{}, fmt.Errorf("idempotency guard named job %q: %w", dup.JobID, err)
			}
			cluster, proc = c, 0
		}
		ad, ferr := b.find(ctx, uctx, p, cluster, proc)
		if ferr != nil {
			var ie *iri.Error
			if errors.As(ferr, &ie) && ie.Status == http.StatusNotFound {
				// Submitted, but not yet readable anywhere.
				return iri.JobResult{}, iri.Conflict(2*time.Second, "A request with this Idempotency-Key is still being processed; retry shortly.")
			}
			return iri.JobResult{}, ferr
		}
		if h, _ := ad.EvaluateAttrString(jobspec.AttrIriRequestHash); h != hash {
			return iri.JobResult{}, iri.Unprocessable("Idempotency-Key", fmt.Sprintf("was already used for a different request (job %d.%d)", cluster, proc))
		}
		j, _ := jobspec.JobFromAd(ad, b.o.Now(), b.o.Schedd.Name(), false)
		return iri.JobResult{Job: j, IdempotencyReply: "hit"}, nil
	case errors.As(err, &unv):
		e := iri.Unavailable("The Idempotency-Key cannot be checked against finished jobs right now; retry later.")
		e.Header = http.Header{"Retry-After": []string{"5"}}
		e.Err = err
		return iri.JobResult{}, e
	case errors.As(err, &kerr):
		e := iri.BadRequest("Idempotency-Key: %s", kerr.Reason)
		e.InvalidParams = []iri.InvalidParam{{Name: "Idempotency-Key", Reason: kerr.Reason}}
		return iri.JobResult{}, e
	}
	return iri.JobResult{}, err
}

// submit submits sub as the user in uctx and returns the cluster. A
// submission with Exact attributes is submitted on hold, given them, and
// released; if that cannot finish, the job is removed.
func (b *Backend) submit(uctx context.Context, sub *jobspec.Submission) (int, error) {
	cluster, err := b.o.Schedd.Submit(uctx, sub.File)
	if err != nil {
		return 0, unavailable("The access point did not take the job.", err)
	}
	if len(sub.Exact) == 0 {
		return cluster, nil
	}
	attrs := map[string]string{jobspec.AttrIriPending: "false"}
	for k, v := range sub.Exact {
		// Translate leaves no line break in an Exact value.
		attrs[k], _ = jobspec.Literal(v)
	}
	id := fmt.Sprintf("%d.0", cluster)
	err = b.o.Schedd.Edit(uctx, cluster, 0, attrs)
	if err == nil {
		var r ActionResult
		r, err = b.o.Schedd.Act(uctx, ActRelease, id, reasonFinished)
		if err == nil && r != htcondor.AR_SUCCESS {
			err = fmt.Errorf("release of %s answered %d", id, r)
		}
	}
	if err != nil {
		if _, rerr := b.o.Schedd.Act(ratelimit.Cleanup(uctx), ActRemove, id, reasonAbandon); rerr != nil {
			b.log.Error("could not remove a job whose submission failed", "job", id, "error", rerr)
		}
		return 0, unavailable("The access point did not take the job.", err)
	}
	return cluster, nil
}

// submitted is the job a fresh submission is answered with. warn, when
// set, is an allocation warning reported in meta_data.
func (b *Backend) submitted(cluster int, sub *jobspec.Submission, warn *allocation.Decision) api.Job {
	now := float64(b.o.Now().Unix())
	msg := "Submitted"
	meta := map[string]any{"cluster_id": int64(cluster), "proc_id": int64(0)}
	if n := b.o.Schedd.Name(); n != "" {
		meta["schedd"] = n
	}
	if len(sub.Notes) > 0 {
		meta["notes"] = sub.Notes
	}
	addAllocationWarning(meta, warn)
	return api.Job{
		Id:     fmt.Sprintf("%d.0", cluster),
		Status: &api.JobStatus{State: api.JobStateQueued, Time: &now, Message: &msg, MetaData: &meta},
	}
}

// ---- update ----

// updatable are the JobSpec fields an update may change, and the job
// attribute each one sets.
var updatable = map[string]bool{
	"resources.memory":                true,
	"resources.cpu_cores_per_process": true,
	"resources.process_count":         true,
	"resources.processes_per_node":    true,
	"attributes.duration":             true,
}

// Update implements iri.Compute: while the job is queued (idle or held),
// its duration, memory and CPU counts may change. Any other difference
// from the submitted spec is NotImplemented.
func (b *Backend) Update(ctx context.Context, p principal.Principal, resourceID, jobID string, spec api.JobSpec, key string) (iri.JobResult, error) {
	if err := b.resource(resourceID); err != nil {
		return iri.JobResult{}, err
	}
	cluster, proc, ok := parseJobID(jobID)
	if !ok {
		return iri.JobResult{}, notFound(jobID)
	}
	uctx, err := b.asUser(ctx, p)
	if err != nil {
		return iri.JobResult{}, err
	}
	// The queued check must see the schedd, not the lagging mirror.
	attrs := append(slices.Clone(jobspec.StatusAttrs), updateAttrs...)
	if a := b.o.Translate.AccountAttribute; a != "" {
		attrs = append(attrs, a)
	}
	ads, err := b.o.Schedd.Query(uctx, b.jobConstraint(p, cluster, proc), attrs, 1, false)
	if err != nil {
		return iri.JobResult{}, unavailable("The access point cannot be read right now.", err)
	}
	ads = b.mine(p, ads)
	if len(ads) == 0 {
		if _, ferr := b.find(ctx, uctx, p, cluster, proc); ferr == nil {
			return iri.JobResult{}, iri.Conflict(0, "Job %s is no longer queued and cannot be updated.", jobID)
		}
		return iri.JobResult{}, notFound(jobID)
	}
	ad := ads[0]
	hash := jobspec.RequestHash(resourceID, spec)
	if key != "" {
		if last, _ := ad.EvaluateAttrString(jobspec.AttrIriLastUpdateKey); last == key {
			if h, _ := ad.EvaluateAttrString(jobspec.AttrIriLastUpdateHash); h != hash {
				return iri.JobResult{}, iri.Unprocessable("Idempotency-Key", "was already used for a different update of this job")
			}
			j, _ := jobspec.JobFromAd(ad, b.o.Now(), b.o.Schedd.Name(), false)
			return iri.JobResult{Job: j, IdempotencyReply: "hit"}, nil
		}
	}
	if st, _ := ad.EvaluateAttrInt("JobStatus"); st != jobspec.JobIdle && st != jobspec.JobHeld {
		return iri.JobResult{}, iri.Conflict(0, "Job %s is no longer queued and cannot be updated.", jobID)
	}
	var old api.JobSpec
	if v, ok := ad.EvaluateAttrString(jobspec.AttrIriJobSpec); ok {
		if s, err := jobspec.DecodeSpec(v); err == nil {
			old = *s
		}
	}
	for _, f := range changedFields(old, spec) {
		if !updatable[f] {
			return iri.JobResult{}, iri.NotImplemented(f, "cannot be changed after submission; only duration, memory and CPU counts can")
		}
	}
	opts, err := b.translateOptions(ctx, p, spec)
	if err != nil {
		return iri.JobResult{}, err
	}
	sub, err := jobspec.Translate(spec, opts)
	if err != nil {
		return iri.JobResult{}, err
	}
	edits, err := requestEdits(sub.File)
	if err != nil {
		return iri.JobResult{}, err
	}
	edits[jobspec.AttrIriJobSpec] = `"` + jobspec.EncodeSpec(spec) + `"`
	if key != "" {
		lit, ok := jobspec.Literal(key)
		if !ok {
			return iri.JobResult{}, iri.Unprocessable("Idempotency-Key", "contains a line break")
		}
		edits[jobspec.AttrIriLastUpdateKey] = lit
		edits[jobspec.AttrIriLastUpdateHash] = `"` + hash + `"`
	}
	warn, err := b.checkUpdate(ctx, p, ad, sub)
	if err != nil {
		return iri.JobResult{}, err
	}
	if err := b.o.Schedd.Edit(uctx, cluster, proc, edits); err != nil {
		return iri.JobResult{}, unavailable("The access point did not apply the update.", err)
	}
	reply := ""
	if key != "" {
		reply = "miss"
	}
	ads, err = b.o.Schedd.Query(uctx, b.jobConstraint(p, cluster, proc), jobspec.StatusAttrs, 1, false)
	if err != nil || len(b.mine(p, ads)) == 0 {
		return iri.JobResult{}, unavailable("The update was applied but the job cannot be read back.", err)
	}
	j, _ := jobspec.JobFromAd(ads[0], b.o.Now(), b.o.Schedd.Name(), false)
	if warn != nil && j.Status != nil {
		meta := map[string]any{}
		if j.Status.MetaData != nil {
			meta = *j.Status.MetaData
		}
		addAllocationWarning(meta, warn)
		j.Status.MetaData = &meta
	}
	return iri.JobResult{Job: j, IdempotencyReply: reply}, nil
}

// updateAttrs are read with a job being updated: what its allocation
// check needs.
var updateAttrs = []string{"GlobalJobId", "AllowedExecuteDuration", "RequestCpus"}

// checkUpdate applies the allocation policy to a change of a queued job:
// from the duration and cores in its ad to those of sub.
func (b *Backend) checkUpdate(ctx context.Context, p principal.Principal, ad *classad.ClassAd, sub *jobspec.Submission) (*allocation.Decision, error) {
	attr := b.o.Translate.AccountAttribute
	if attr == "" {
		attr = "ProjectName"
	}
	project, _ := ad.EvaluateAttrString(attr)
	if b.o.AllocationUpdate == nil || project == "" {
		return nil, nil
	}
	old := allocation.Request{Project: project}
	old.Seconds, _ = ad.EvaluateAttrInt("AllowedExecuteDuration")
	old.Cpus, _ = ad.EvaluateAttrInt("RequestCpus")
	// A field the update leaves out keeps its value.
	req := allocation.Request{Project: project, Seconds: sub.Duration, Cpus: sub.Cpus}
	if req.Cpus == 0 {
		req.Cpus = old.Cpus
	}
	if req.Seconds == 0 {
		req.Seconds = old.Seconds
	}
	key, _ := allocation.JobKey(ad)
	d, err := b.o.AllocationUpdate(ctx, old, req, key)
	return b.allocationOutcome(p, project, d, err)
}

// addAllocationWarning reports an allocation warning in a job's meta_data.
func addAllocationWarning(meta map[string]any, warn *allocation.Decision) {
	if warn == nil {
		return
	}
	meta["allocation_warning"] = warn.Message
	if warn.NoAllocation {
		return
	}
	meta["allocation"] = map[string]any{
		"allocation_id": warn.AllocationID,
		"limit":         warn.Limit,
		"used":          warn.Used,
		"reserved":      warn.Reserved,
		"remaining":     warn.Remaining,
		"cost":          warn.Cost,
	}
}

// requestEdits are the resource attributes of a translated submission,
// as qedit values: the request_* and allowed_execute_duration lines,
// read back through golang-htcondor's own submit engine so that update
// and submit agree.
func requestEdits(file string) (map[string]string, error) {
	sf, err := htcondor.ParseSubmitFile(strings.NewReader(file))
	if err != nil {
		return nil, fmt.Errorf("re-reading an update's submit file: %w", err)
	}
	ad, err := sf.MakeJobAd(htcondor.JobID{Cluster: 1, Proc: 0}, nil)
	if err != nil {
		return nil, fmt.Errorf("re-reading an update's submit file: %w", err)
	}
	out := map[string]string{}
	for _, a := range []string{"RequestCpus", "RequestMemory", "AllowedExecuteDuration"} {
		if e, ok := ad.Lookup(a); ok {
			out[a] = e.String()
		}
	}
	return out, nil
}

// ---- reads ----

// Get implements iri.Compute.
func (b *Backend) Get(ctx context.Context, p principal.Principal, resourceID, jobID string, q iri.JobQuery) (api.Job, error) {
	if err := b.resource(resourceID); err != nil {
		return api.Job{}, err
	}
	cluster, proc, ok := parseJobID(jobID)
	if !ok {
		return api.Job{}, notFound(jobID)
	}
	uctx, err := b.asUser(ctx, p)
	if err != nil {
		return api.Job{}, err
	}
	ad, err := b.find(ctx, uctx, p, cluster, proc)
	if err != nil {
		return api.Job{}, err
	}
	if !q.Historical && !b.recent(ad) {
		return api.Job{}, notFound(jobID)
	}
	j, _ := jobspec.JobFromAd(ad, b.o.Now(), b.o.Schedd.Name(), q.IncludeSpec)
	return j, nil
}

// recent reports whether a job is in the queue or left it within
// RecentWindow.
func (b *Backend) recent(ad *classad.ClassAd) bool {
	entered, ok := ad.EvaluateAttrInt("EnteredHistoryTime")
	if !ok {
		return true // in the queue
	}
	return b.o.Now().Sub(time.Unix(entered, 0)) <= b.o.RecentWindow
}

// find reads one of p's IRI jobs: from the mirror's queue, then its
// history, then the live schedd (a job the mirror has not seen yet, or
// everything while the mirror is unreachable). Another user's job, a
// task job and a missing job are all NotFound.
func (b *Backend) find(ctx, uctx context.Context, p principal.Principal, cluster, proc int) (*classad.ClassAd, error) {
	cons := b.jobConstraint(p, cluster, proc)
	mirrorOK := false
	if b.o.Mirror != nil {
		mirrorOK = true
		for _, table := range []string{TableJobs, TableHistory} {
			ads, err := b.o.Mirror.Query(ctx, table, cons, jobspec.StatusAttrs, 1)
			if err != nil {
				b.log.Warn("htcondordb read failed; reading the schedd", "table", table, "error", err)
				mirrorOK = false
				break
			}
			if ads = b.mine(p, ads); len(ads) > 0 {
				return ads[0], nil
			}
		}
	}
	ads, qerr := b.o.Schedd.Query(uctx, cons, jobspec.StatusAttrs, 1, false)
	if ads = b.mine(p, ads); qerr == nil && len(ads) > 0 {
		return ads[0], nil
	}
	// Not in the queue. With the mirror up the job may still have just
	// left the queue ahead of the mirror's history; ask the schedd's own
	// history, which also answers everything while the mirror is down.
	hist, herr := b.o.Schedd.History(uctx, cons, jobspec.StatusAttrs, 1)
	if hist = b.mine(p, hist); herr == nil && len(hist) > 0 {
		return hist[0], nil
	}
	if !mirrorOK && (qerr != nil || herr != nil) {
		return nil, unavailable("Job status cannot be read right now.", errors.Join(qerr, herr))
	}
	return nil, notFound(fmt.Sprintf("%d.%d", cluster, proc))
}

// List implements iri.Compute.
func (b *Backend) List(ctx context.Context, p principal.Principal, resourceID string, q iri.JobQuery, page iri.Page, filters map[string]any) ([]api.Job, error) {
	if err := b.resource(resourceID); err != nil {
		return nil, err
	}
	match, err := parseFilters(filters)
	if err != nil {
		return nil, err
	}
	uctx, err := b.asUser(ctx, p)
	if err != nil {
		return nil, err
	}
	cons := b.userConstraint(p)
	hcons := cons
	if !q.Historical {
		floor := b.o.Now().Add(-b.o.RecentWindow).Unix()
		hcons = fmt.Sprintf("(%s) && EnteredHistoryTime >= %d", cons, floor)
	}

	// The queue comes from the schedd: htcondordb's copy lags it, and a
	// job just submitted must be listed. History, the larger set, comes
	// from htcondordb. Either falls back to the other source.
	queue, err := b.o.Schedd.Query(uctx, cons, jobspec.StatusAttrs, maxList, false)
	if err != nil {
		if b.o.Mirror == nil {
			return nil, unavailable("Jobs cannot be listed right now.", err)
		}
		b.log.Warn("schedd query failed; reading htcondordb", "error", err)
		if queue, err = b.o.Mirror.Query(ctx, TableJobs, cons, jobspec.StatusAttrs, maxList); err != nil {
			return nil, unavailable("Jobs cannot be listed right now.", err)
		}
	}
	var hist []*classad.ClassAd
	if q.Historical || b.o.RecentWindow > 0 {
		err = errNoMirror
		if b.o.Mirror != nil {
			if hist, err = b.o.Mirror.Query(ctx, TableHistory, hcons, jobspec.StatusAttrs, maxList); err != nil {
				b.log.Warn("htcondordb read failed; reading the schedd's history", "error", err)
			}
		}
		if err != nil {
			if hist, err = b.o.Schedd.History(uctx, hcons, jobspec.StatusAttrs, maxList); err != nil {
				return nil, unavailable("Jobs cannot be listed right now.", err)
			}
		}
	}

	// A job leaving the queue can be in both tables for a moment; its
	// history record is the final word.
	byID := map[string]*classad.ClassAd{}
	for _, set := range [][]*classad.ClassAd{b.mine(p, queue), b.mine(p, hist)} {
		for _, ad := range set {
			if id, ok := jobspec.JobID(ad); ok {
				byID[id] = ad
			}
		}
	}
	now, name := b.o.Now(), b.o.Schedd.Name()
	jobs := make([]api.Job, 0, len(byID))
	for _, ad := range byID {
		j, ok := jobspec.JobFromAd(ad, now, name, q.IncludeSpec)
		if !ok || !match(j, ad) {
			continue
		}
		jobs = append(jobs, j)
	}
	// Newest first.
	slices.SortFunc(jobs, func(x, y api.Job) int {
		xc, xp, _ := parseJobID(x.Id)
		yc, yp, _ := parseJobID(y.Id)
		return cmp.Or(cmp.Compare(yc, xc), cmp.Compare(yp, xp))
	})
	if page.Offset >= len(jobs) {
		return []api.Job{}, nil
	}
	jobs = jobs[page.Offset:]
	if page.Limit >= 0 && page.Limit < len(jobs) {
		jobs = jobs[:page.Limit]
	}
	return jobs, nil
}

// parseFilters reads the getJobs body: "state" (one IRI state or a list)
// and "name" (the job's name). Any other key is refused.
func parseFilters(filters map[string]any) (func(api.Job, *classad.ClassAd) bool, error) {
	var states []api.JobState
	var name *string
	keys := make([]string, 0, len(filters))
	for k := range filters {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		v := filters[k]
		switch k {
		case "state":
			add := func(x any) bool {
				s, ok := x.(string)
				if !ok || !validState(api.JobState(s)) {
					return false
				}
				states = append(states, api.JobState(s))
				return true
			}
			ok := true
			switch vv := v.(type) {
			case []any:
				for _, x := range vv {
					ok = ok && add(x)
				}
			default:
				ok = add(v)
			}
			if !ok {
				return nil, iri.Unprocessable("filters.state", "must be a job state or a list of job states")
			}
		case "name":
			s, ok := v.(string)
			if !ok {
				return nil, iri.Unprocessable("filters.name", "must be a string")
			}
			name = &s
		default:
			return nil, iri.Unprocessable("filters."+k, "is not a filter this deployment supports (state, name)")
		}
	}
	return func(j api.Job, ad *classad.ClassAd) bool {
		if len(states) > 0 && (j.Status == nil || !slices.Contains(states, j.Status.State)) {
			return false
		}
		if name != nil {
			n, _ := ad.EvaluateAttrString("JobBatchName")
			if n != *name {
				return false
			}
		}
		return true
	}, nil
}

func validState(s api.JobState) bool {
	switch s {
	case api.JobStateNew, api.JobStateQueued, api.JobStateHeld, api.JobStateActive,
		api.JobStateCompleted, api.JobStateFailed, api.JobStateCanceled:
		return true
	}
	return false
}

// ---- cancel ----

// Cancel implements iri.Compute. Canceling a job that has already
// finished (completed, failed or canceled) succeeds and changes nothing:
// the client's intent, that the job not run, already holds.
func (b *Backend) Cancel(ctx context.Context, p principal.Principal, resourceID, jobID string) error {
	if err := b.resource(resourceID); err != nil {
		return err
	}
	cluster, proc, ok := parseJobID(jobID)
	if !ok {
		return notFound(jobID)
	}
	uctx, err := b.asUser(ctx, p)
	if err != nil {
		return err
	}
	ad, err := b.find(ctx, uctx, p, cluster, proc)
	if err != nil {
		return err
	}
	if st := jobspec.Status(ad, b.o.Now(), ""); jobspec.Terminal(st.State) {
		return nil
	}
	r, err := b.o.Schedd.Act(uctx, ActRemove, fmt.Sprintf("%d.%d", cluster, proc), reasonCancel)
	if err != nil {
		return unavailable("The access point did not cancel the job.", err)
	}
	switch r {
	case htcondor.AR_SUCCESS, htcondor.AR_ALREADY_DONE, htcondor.AR_BAD_STATUS, htcondor.AR_NOT_FOUND:
		// Removed now, already being removed, or finished and gone
		// between the read and the remove.
		return nil
	case htcondor.AR_PERMISSION_DENIED:
		return notFound(jobID)
	}
	return unavailable("The access point did not cancel the job.", fmt.Errorf("remove of %s answered %d", jobID, r))
}

// ---- helpers ----

func (b *Backend) resource(id string) error {
	if id != b.o.ResourceID {
		return iri.NotFound("No compute resource %s.", id)
	}
	return nil
}

func (b *Backend) translateOptions(ctx context.Context, p principal.Principal, spec api.JobSpec) (jobspec.Options, error) {
	o := b.o.Translate
	o.ResourceID = b.o.ResourceID
	o.User = p.LocalUser
	o.Accounts = nil
	o.TestJob = iri.IsTestJob(ctx)
	if spec.Attributes == nil || spec.Attributes.Account == nil || *spec.Attributes.Account == "" {
		return o, nil
	}
	switch {
	case b.o.Projects != nil:
		projects, err := b.o.Projects(ctx, p)
		if err != nil {
			var ie *iri.Error
			if errors.As(err, &ie) {
				return o, ie
			}
			return o, unavailable("Your projects cannot be read right now.", err)
		}
		o.Accounts = projects
	case p.Project != "":
		o.Accounts = []string{p.Project}
	}
	return o, nil
}

func (b *Backend) asUser(ctx context.Context, p principal.Principal) (context.Context, error) {
	uctx, err := b.o.AsUser(ctx, p.LocalUser)
	if err != nil {
		return nil, unavailable("The server cannot act as your account right now.", err)
	}
	return uctx, nil
}

// userConstraint selects p's IRI jobs. Task jobs, the user's own
// condor_submit jobs and every other account's jobs are left out.
func (b *Backend) userConstraint(p principal.Principal) string {
	return "(" + ownerClause(p) + ") && " + jobspec.AttrIriJob + " =?= true"
}

func (b *Backend) jobConstraint(p principal.Principal, cluster, proc int) string {
	return fmt.Sprintf("ClusterId == %d && ProcId == %d && %s", cluster, proc, b.userConstraint(p))
}

func ownerClause(p principal.Principal) string {
	c, err := ownerscope.OwnerClause(context.Background(), p.LocalUser)
	if err != nil {
		// LocalUser is never empty (principal.Principal), so this
		// cannot happen; refuse to match anything if it does.
		return "false"
	}
	return c
}

// mine keeps the ads owned by exactly p's account. The constraint already
// says so, but ClassAd == folds case, and an account is case-sensitive.
func (b *Backend) mine(p principal.Principal, ads []*classad.ClassAd) []*classad.ClassAd {
	out := ads[:0:0]
	for _, ad := range ads {
		if o, _ := ad.EvaluateAttrString("Owner"); o == p.LocalUser {
			if is, _ := ad.EvaluateAttrBool(jobspec.AttrIriJob); is {
				out = append(out, ad)
			}
		}
	}
	return out
}

// parseJobID reads "<cluster>.<proc>".
func parseJobID(id string) (cluster, proc int, ok bool) {
	c, p, found := strings.Cut(id, ".")
	if !found {
		return 0, 0, false
	}
	var err error
	if cluster, err = strconv.Atoi(c); err != nil || cluster <= 0 || strconv.Itoa(cluster) != c {
		return 0, 0, false
	}
	if proc, err = strconv.Atoi(p); err != nil || proc < 0 || strconv.Itoa(proc) != p {
		return 0, 0, false
	}
	return cluster, proc, true
}

func notFound(jobID string) *iri.Error {
	return iri.NotFound("No job %s.", jobID)
}

func unavailable(detail string, err error) *iri.Error {
	e := iri.Unavailable("%s", detail)
	e.Err = err
	return e
}

// guardLookups is the idempotency guard's view: the live queue from the
// schedd as the submitting user (the ctx Begin is given), history from
// the mirror.
type guardLookups struct{ b *Backend }

func (g guardLookups) Queue(ctx context.Context, constraint string, attrs []string, limit int) ([]*classad.ClassAd, error) {
	return g.b.o.Schedd.Query(ctx, constraint, attrs, limit, true)
}

func (g guardLookups) History(ctx context.Context, constraint string, attrs []string, limit int) ([]*classad.ClassAd, error) {
	if g.b.o.Mirror == nil {
		return nil, idempotency.ErrHistoryUnavailable
	}
	ads, err := g.b.o.Mirror.Query(ctx, TableHistory, constraint, attrs, limit)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", idempotency.ErrHistoryUnavailable, err)
	}
	return ads, nil
}

func (g guardLookups) HistoryConfigured() bool { return g.b.o.Mirror != nil }

// changedFields lists the JobSpec fields (JSON paths, sorted) whose
// values differ between a and b. The resources, attributes and container
// objects are compared field by field; every other field as a whole.
func changedFields(a, b api.JobSpec) []string {
	am, bm := asMap(a), asMap(b)
	var out []string
	for _, k := range unionKeys(am, bm) {
		av, bv := am[k], bm[k]
		ao, aok := av.(map[string]any)
		bo, bok := bv.(map[string]any)
		if (k == "resources" || k == "attributes" || k == "container") && (aok || av == nil) && (bok || bv == nil) {
			for _, f := range unionKeys(ao, bo) {
				if !reflect.DeepEqual(ao[f], bo[f]) {
					out = append(out, k+"."+f)
				}
			}
			continue
		}
		if !reflect.DeepEqual(av, bv) {
			out = append(out, k)
		}
	}
	return out
}

func asMap(s api.JobSpec) map[string]any {
	b, _ := json.Marshal(s)
	m := map[string]any{}
	_ = json.Unmarshal(b, &m)
	// An explicit null and an absent field mean the same.
	for k, v := range m {
		if v == nil {
			delete(m, k)
		}
		if o, ok := v.(map[string]any); ok {
			for f, fv := range o {
				if fv == nil {
					delete(o, f)
				}
			}
		}
	}
	return m
}

func unionKeys(a, b map[string]any) []string {
	keys := make([]string, 0, len(a)+len(b))
	for k := range a {
		keys = append(keys, k)
	}
	for k := range b {
		if _, ok := a[k]; !ok {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	return keys
}
