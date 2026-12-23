package cecompute

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os/user"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/webapi/idempotency"
	"github.com/htcondor/golang-htcondor/webapi/ownerscope"

	"github.com/bbockelm/htcondor-iri/api"
	"github.com/bbockelm/htcondor-iri/condor"
	"github.com/bbockelm/htcondor-iri/iri"
	"github.com/bbockelm/htcondor-iri/principal"
)

// Resource is one compute resource: a batch queue behind a CE route.
type Resource struct {
	ID    string
	Queue string
}

// Schedd is what Compute needs from the CE's schedd, as the calling user.
type Schedd interface {
	// Submit submits ad as one new job and returns its cluster id.
	Submit(ctx context.Context, owner string, ad *classad.ClassAd) (int, error)
	// Query reads the live queue.
	Query(ctx context.Context, localUser, constraint string, attrs []string, limit int) ([]*classad.ClassAd, error)
	// Remove removes jobs by id.
	Remove(ctx context.Context, localUser string, ids []string, reason string) error
	// Name is the schedd's name, for meta_data ("" when unknown).
	Name() string
}

// Mirror reads htcondordb's copy of the CE schedd's queue ("jobs") and
// history ("history").
type Mirror interface {
	Query(ctx context.Context, table, constraint string, attrs []string, limit int) ([]*classad.ClassAd, error)
}

// Tables in htcondordb's ScheddSync mode.
const (
	TableJobs    = "jobs"
	TableHistory = "history"
)

// Options configures New.
type Options struct {
	Resources []Resource
	// Roots are the filesystem roots jobs may use.
	Roots []string
	// UIDDomain qualifies a local user for the idempotency guard.
	UIDDomain string
	// Exclusive, MultiNode and CustomAttributes are Translate's.
	Exclusive        string
	MultiNode        string
	CustomAttributes map[string]string

	// Schedd submits, queries and removes as the user.
	Schedd Schedd
	// Mirror reads the queue and history. Required.
	Mirror Mirror
	// Routes checks each job against the CE's routes before submit.
	// Required.
	Routes RouteChecker

	// HistoryWindow bounds the idempotency guard's history check
	// (IRI_IDEMPOTENCY_HISTORY_WINDOW).
	HistoryWindow time.Duration
	// RecentWindow is how long a finished job still answers getJobs
	// with historical=false. Default 1 day.
	RecentWindow time.Duration

	// HomeDir returns a user's home directory; nil uses the host's
	// account database.
	HomeDir func(user string) (string, error)
	Now     func() time.Time
	Logger  *slog.Logger
}

// Compute is iri.Compute for an HTCondor-CE.
type Compute struct {
	o      Options
	guard  *idempotency.Guard
	byID   map[string]Resource
	log    *slog.Logger
	now    func() time.Time
	homeOf func(string) (string, error)
}

var _ iri.Compute = (*Compute)(nil)

// New returns a Compute.
func New(o Options) (*Compute, error) {
	if o.Schedd == nil || o.Mirror == nil || o.Routes == nil {
		return nil, errors.New("cecompute: Schedd, Mirror and Routes are required")
	}
	if o.UIDDomain == "" {
		return nil, errors.New("cecompute: UIDDomain is required")
	}
	c := &Compute{o: o, byID: map[string]Resource{}, log: o.Logger, now: o.Now, homeOf: o.HomeDir}
	for _, r := range o.Resources {
		if r.Queue == "" {
			return nil, fmt.Errorf("cecompute: resource %s has no queue", r.ID)
		}
		c.byID[r.ID] = r
	}
	if c.log == nil {
		c.log = slog.Default()
	}
	if c.now == nil {
		c.now = time.Now
	}
	if c.homeOf == nil {
		c.homeOf = func(name string) (string, error) {
			u, err := user.Lookup(name)
			if err != nil {
				return "", err
			}
			return u.HomeDir, nil
		}
	}
	if c.o.RecentWindow <= 0 {
		c.o.RecentWindow = 24 * time.Hour
	}
	c.guard = idempotency.NewGuard(idempotency.Config{Mode: idempotency.ModeFull, HistoryWindow: o.HistoryWindow}, guardLookups{c})
	return c, nil
}

func (c *Compute) resource(id string) (Resource, error) {
	r, ok := c.byID[id]
	if !ok {
		return Resource{}, iri.NotFound("compute resource %s is not served by this HTCondor-CE", id)
	}
	return r, nil
}

func (c *Compute) actor(p principal.Principal) string { return p.LocalUser + "@" + c.o.UIDDomain }

// baseSubmit is the submit file every source job starts from. Everything
// a JobSpec decides is set on the job ad afterwards, so no user value
// passes through the submit language.
const baseSubmit = "universe = vanilla\nexecutable = " + launchCmd + "\ntransfer_executable = false\nqueue\n"

// Submit implements iri.Compute.
func (c *Compute) Submit(ctx context.Context, p principal.Principal, resourceID string, spec api.JobSpec, key string) (iri.JobResult, error) {
	res, err := c.resource(resourceID)
	if err != nil {
		return iri.JobResult{}, err
	}
	home, herr := c.homeOf(p.LocalUser)
	if herr != nil {
		home = ""
	}
	t, err := Translate(spec, TranslateOptions{
		ResourceID: res.ID, Queue: res.Queue, Roots: c.o.Roots, HomeDir: home,
		Exclusive: c.o.Exclusive, MultiNode: c.o.MultiNode, CustomAttributes: c.o.CustomAttributes,
		TestJob: iri.IsTestJob(ctx),
	})
	if err != nil {
		return iri.JobResult{}, err
	}

	gctx := withUser(ctx, p.LocalUser)
	if key != "" {
		gctx = idempotency.WithKey(gctx, key)
	}
	claim, file, err := c.guard.Begin(gctx, c.actor(p), baseSubmit)
	if err != nil {
		return c.duplicate(ctx, p, resourceID, t.Hash, key, err)
	}
	defer claim.Abandon()

	ad, err := buildAd(file, t)
	if err != nil {
		return iri.JobResult{}, err
	}
	if err := c.checkRoute(ctx, p, ad, t); err != nil {
		return iri.JobResult{}, err
	}

	cluster, err := c.o.Schedd.Submit(ctx, p.LocalUser, ad)
	if err != nil {
		return iri.JobResult{}, fmt.Errorf("submitting to the CE schedd as %s: %w", p.LocalUser, err)
	}
	claim.Commit(cluster)
	ad.InsertAttr("ClusterId", int64(cluster))
	ad.InsertAttr("ProcId", 0)
	ad.InsertAttrString("Owner", p.LocalUser)
	ad.InsertAttr("EnteredCurrentStatus", c.now().Unix())
	j, _ := JobFromAds(ad, nil, c.o.Schedd.Name(), false)
	reply := ""
	if key != "" {
		reply = "miss"
	}
	c.log.Info("submitted CE job", "user", p.LocalUser, "job", j.Id, "resource", resourceID, "nodes", t.Nodes)
	return iri.JobResult{Job: j, IdempotencyReply: reply}, nil
}

// buildAd makes the source job's ad from the guard's submit file (the base
// file, plus the idempotency key when there is one) and the translation.
func buildAd(file string, t *Translation) (*classad.ClassAd, error) {
	sf, err := htcondor.ParseSubmitFile(strings.NewReader(file))
	if err != nil {
		return nil, fmt.Errorf("parsing the base submit file: %w", err)
	}
	ad, err := sf.MakeJobAd(htcondor.JobID{Cluster: 0, Proc: 0}, nil)
	if err != nil {
		return nil, fmt.Errorf("making the job ad: %w", err)
	}
	for _, name := range sortedKeys(t.Attrs) {
		switch v := t.Attrs[name].(type) {
		case string:
			ad.InsertAttrString(name, v)
		case int64:
			ad.InsertAttr(name, v)
		case bool:
			ad.InsertAttrBool(name, v)
		default:
			return nil, fmt.Errorf("attribute %s has unsupported type %T", name, v)
		}
	}
	return ad, nil
}

// checkRoute refuses a job no CE route accepts, and a multi-node job whose
// route drops the node count.
func (c *Compute) checkRoute(ctx context.Context, p principal.Principal, ad *classad.ClassAd, t *Translation) error {
	probe := cloneAd(ad)
	// The router never considers a job without an Owner.
	probe.InsertAttrString("Owner", p.LocalUser)
	m, err := c.o.Routes.Match(ctx, probe)
	if err != nil {
		return fmt.Errorf("route check: %w", err)
	}
	if m.Route == "" {
		q, _ := ad.EvaluateAttrString("queue")
		detail := fmt.Sprintf("no route on this HTCondor-CE accepts the job (queue %q", q)
		if len(m.Routes) > 0 {
			detail += "; routes: " + strings.Join(m.Routes, ", ")
		}
		detail += "); it would never leave the CE's queue"
		return iri.Unprocessable("attributes.queue_name", detail)
	}
	if t.Nodes > 1 && c.o.MultiNode != MultiNodeYes {
		routed, err := c.o.Routes.Route(ctx, probe)
		if err != nil {
			return fmt.Errorf("route check: %w", err)
		}
		if !spansNodes(routed, t) {
			got := int64(0)
			if routed != nil {
				got, _ = routed.EvaluateAttrInt("HostNumber")
			}
			return iri.NotImplemented("resources.node_count",
				fmt.Sprintf("route %s on this HTCondor-CE does not pass a node count to the batch system (it would ask for %d node(s), not %d)", m.Route, got, t.Nodes))
		}
	}
	return nil
}

// spansNodes reports whether BLAHP, given the routed job, asks the batch
// system for t's nodes: -N HostNumber, and, when t places its cores
// evenly, --ntasks-per-node SMPGranularity. BLAHP from HTCondor 26.2 on
// writes -N whenever HostNumber is set; earlier BLAHP leaves it out for a
// job with SMPGranularity and without WholeNodes. A route that sets
// HostNumber to 1 therefore gets -N 1 next to --ntasks-per-node from the
// newer BLAHP, which Slurm refuses for more than one node's tasks.
func spansNodes(routed *classad.ClassAd, t *Translation) bool {
	if routed == nil {
		return false
	}
	hosts, _ := routed.EvaluateAttrInt("HostNumber")
	gran, _ := routed.EvaluateAttrInt("SMPGranularity")
	return hosts == int64(t.Nodes) && (t.CoresPerNode == 0 || gran == int64(t.CoresPerNode))
}

// cloneAd copies ad's attributes into a new ad.
func cloneAd(ad *classad.ClassAd) *classad.ClassAd {
	out := classad.New()
	for _, n := range ad.GetAttributes() {
		if e, ok := ad.Lookup(n); ok {
			out.InsertExpr(n, e)
		}
	}
	return out
}

// duplicate answers a submission the guard refused.
func (c *Compute) duplicate(ctx context.Context, p principal.Principal, resourceID, hash, key string, err error) (iri.JobResult, error) {
	var dup *idempotency.DuplicateError
	var unv *idempotency.UnverifiableError
	var kerr *idempotency.KeyError
	switch {
	case errors.As(err, &dup):
		if dup.JobID == "" {
			return iri.JobResult{}, iri.Conflict(2*time.Second, "a submission with this Idempotency-Key is in progress")
		}
		id := dup.JobID
		if !strings.Contains(id, ".") {
			id += ".0"
		}
		src, routed, ferr := c.find(ctx, p, resourceID, id, true)
		if ferr != nil {
			var ie *iri.Error
			if errors.As(ferr, &ie) && ie.Status == 404 {
				return iri.JobResult{}, iri.Unprocessable("Idempotency-Key", "the key was used for a different request")
			}
			return iri.JobResult{}, ferr
		}
		if h, _ := src.EvaluateAttrString(AttrIriRequestHash); h != hash {
			return iri.JobResult{}, iri.Unprocessable("Idempotency-Key", "the key was used with a different request body")
		}
		j, _ := JobFromAds(src, routed, c.o.Schedd.Name(), false)
		return iri.JobResult{Job: j, IdempotencyReply: "hit"}, nil
	case errors.As(err, &unv):
		return iri.JobResult{}, iri.Unavailable("cannot check the Idempotency-Key against finished jobs right now; retry later")
	case errors.As(err, &kerr):
		return iri.JobResult{}, iri.BadRequest("Idempotency-Key: %s", kerr.Reason)
	}
	return iri.JobResult{}, err
}

// Update implements iri.Compute. A CE hands a job to its batch system
// within seconds of submit, after which a change to the source job does
// not reach the batch job.
func (c *Compute) Update(ctx context.Context, p principal.Principal, resourceID, jobID string, _ api.JobSpec, _ string) (iri.JobResult, error) {
	if _, err := c.resource(resourceID); err != nil {
		return iri.JobResult{}, err
	}
	if _, _, err := c.find(ctx, p, resourceID, jobID, true); err != nil {
		return iri.JobResult{}, err
	}
	return iri.JobResult{}, iri.NotImplemented("", "jobs on an HTCondor-CE cannot be updated: the CE hands each job to the batch system as soon as it is submitted")
}

// Get implements iri.Compute. A finished job is returned whatever
// q.Historical says: clients poll with historical=false until a job is
// done, and a finished job missing from the answer would read as lost.
func (c *Compute) Get(ctx context.Context, p principal.Principal, resourceID, jobID string, q iri.JobQuery) (api.Job, error) {
	if _, err := c.resource(resourceID); err != nil {
		return api.Job{}, err
	}
	src, routed, err := c.find(ctx, p, resourceID, jobID, true)
	if err != nil {
		return api.Job{}, err
	}
	j, _ := JobFromAds(src, routed, c.o.Schedd.Name(), q.IncludeSpec)
	return j, nil
}

// parseJobID splits "<cluster>.<proc>".
func parseJobID(id string) (int64, int64, bool) {
	cs, ps, ok := strings.Cut(id, ".")
	if !ok {
		return 0, 0, false
	}
	cl, err1 := strconv.ParseInt(cs, 10, 64)
	pr, err2 := strconv.ParseInt(ps, 10, 64)
	if err1 != nil || err2 != nil || cl <= 0 || pr < 0 {
		return 0, 0, false
	}
	return cl, pr, true
}

// mine is the constraint selecting p's IRI source jobs on resourceID.
func (c *Compute) mine(p principal.Principal, resourceID string) string {
	return fmt.Sprintf("Owner == %s && %s =?= true && %s == %s && RoutedFromJobId =?= undefined",
		ownerscope.StringLit(p.LocalUser), AttrIriJob, AttrIriResource, ownerscope.StringLit(resourceID))
}

// find returns one of p's source jobs and its routed job (nil when the
// routed job is not in this schedd, as for routes to an HTCondor pool).
// The mirror answers first; a job it has not seen yet is read from the
// schedd. withRouted false skips the routed job.
func (c *Compute) find(ctx context.Context, p principal.Principal, resourceID, jobID string, withRouted bool) (*classad.ClassAd, *classad.ClassAd, error) {
	cl, pr, ok := parseJobID(jobID)
	if !ok {
		return nil, nil, iri.NotFound("job %s not found", jobID)
	}
	cons := fmt.Sprintf("ClusterId == %d && ProcId == %d && %s", cl, pr, c.mine(p, resourceID))
	var src *classad.ClassAd
	var mirrorErr error
	for _, table := range []string{TableJobs, TableHistory} {
		ads, err := c.o.Mirror.Query(ctx, table, cons, SourceAttrs, 1)
		if err != nil {
			mirrorErr = err
			continue
		}
		if len(ads) > 0 {
			src = ads[0]
			break
		}
	}
	if mirrorErr != nil {
		c.log.Warn("reading the htcondordb mirror", "job", jobID, "error", mirrorErr)
	}
	if src == nil {
		ads, err := c.o.Schedd.Query(ctx, p.LocalUser, cons, SourceAttrs, 1)
		switch {
		case err != nil && mirrorErr != nil:
			return nil, nil, fmt.Errorf("reading job %s: mirror: %v; schedd: %w", jobID, mirrorErr, err)
		case err != nil:
			c.log.Warn("schedd fallback read failed", "job", jobID, "error", err)
		case len(ads) > 0:
			src = ads[0]
		}
	}
	if src == nil {
		return nil, nil, iri.NotFound("job %s not found", jobID)
	}
	if !withRouted {
		return src, nil, nil
	}
	routed, err := c.routedOf(ctx, fmt.Sprintf("%d.%d", cl, pr))
	if err != nil {
		c.log.Warn("reading the routed job", "job", jobID, "error", err)
	}
	return src, routed, nil
}

// routedOf returns the routed job of source job id, from the mirror.
func (c *Compute) routedOf(ctx context.Context, id string) (*classad.ClassAd, error) {
	cons := "RoutedFromJobId == " + ownerscope.StringLit(id)
	var firstErr error
	for _, table := range []string{TableJobs, TableHistory} {
		ads, err := c.o.Mirror.Query(ctx, table, cons, RoutedAttrs, 1)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if len(ads) > 0 {
			return ads[0], nil
		}
	}
	return nil, firstErr
}

// List implements iri.Compute.
func (c *Compute) List(ctx context.Context, p principal.Principal, resourceID string, q iri.JobQuery, page iri.Page, filters map[string]any) ([]api.Job, error) {
	if _, err := c.resource(resourceID); err != nil {
		return nil, err
	}
	match, err := parseFilters(filters)
	if err != nil {
		return nil, err
	}
	mine := c.mine(p, resourceID)
	seen := map[string]bool{}
	var srcs []*classad.ClassAd
	add := func(ads []*classad.ClassAd) {
		for _, ad := range ads {
			if id, ok := JobID(ad); ok && !seen[id] {
				seen[id] = true
				srcs = append(srcs, ad)
			}
		}
	}
	live, err := c.o.Mirror.Query(ctx, TableJobs, mine+" && ProcId >= 0", SourceAttrs, -1)
	if err != nil {
		return nil, fmt.Errorf("reading the queue mirror: %w", err)
	}
	add(live)
	hcons := mine
	if !q.Historical {
		hcons += fmt.Sprintf(" && EnteredHistoryTime >= %d", c.now().Add(-c.o.RecentWindow).Unix())
	}
	hist, err := c.o.Mirror.Query(ctx, TableHistory, hcons, SourceAttrs, -1)
	if err != nil {
		return nil, fmt.Errorf("reading the history mirror: %w", err)
	}
	add(hist)

	routed := map[string]*classad.ClassAd{}
	rcons := fmt.Sprintf("Owner == %s && %s =?= true && RoutedFromJobId isnt undefined", ownerscope.StringLit(p.LocalUser), AttrIriJob)
	for _, table := range []string{TableHistory, TableJobs} { // live rows win
		ads, err := c.o.Mirror.Query(ctx, table, rcons, RoutedAttrs, -1)
		if err != nil {
			c.log.Warn("reading routed jobs", "table", table, "error", err)
			continue
		}
		for _, ad := range ads {
			if from, ok := ad.EvaluateAttrString("RoutedFromJobId"); ok {
				routed[from] = ad
			}
		}
	}

	jobs := make([]api.Job, 0, len(srcs))
	for _, src := range srcs {
		id, _ := JobID(src)
		j, ok := JobFromAds(src, routed[id], c.o.Schedd.Name(), q.IncludeSpec)
		if ok && match(j) {
			jobs = append(jobs, j)
		}
	}
	sort.Slice(jobs, func(a, b int) bool {
		ca, pa, _ := parseJobID(jobs[a].Id)
		cb, pb, _ := parseJobID(jobs[b].Id)
		if ca != cb {
			return ca < cb
		}
		return pa < pb
	})
	if page.Offset >= len(jobs) {
		return []api.Job{}, nil
	}
	jobs = jobs[page.Offset:]
	if page.Limit > 0 && len(jobs) > page.Limit {
		jobs = jobs[:page.Limit]
	}
	return jobs, nil
}

// parseFilters reads the getJobs filter body: "state" (a state or a list
// of them) and "name" (the job name). Any other key is refused.
func parseFilters(f map[string]any) (func(api.Job) bool, error) {
	states := map[api.JobState]bool{}
	name := ""
	for k, v := range f {
		switch k {
		case "state":
			switch x := v.(type) {
			case string:
				states[api.JobState(x)] = true
			case []any:
				for _, e := range x {
					s, ok := e.(string)
					if !ok {
						return nil, iri.Unprocessable("state", "must be a job state or a list of them")
					}
					states[api.JobState(s)] = true
				}
			default:
				return nil, iri.Unprocessable("state", "must be a job state or a list of them")
			}
		case "name":
			s, ok := v.(string)
			if !ok {
				return nil, iri.Unprocessable("name", "must be a string")
			}
			name = s
		default:
			return nil, iri.Unprocessable(k, "is not a filter this server supports (state, name)")
		}
	}
	return func(j api.Job) bool {
		if len(states) > 0 && (j.Status == nil || !states[j.Status.State]) {
			return false
		}
		if name != "" {
			if j.JobSpec == nil || j.JobSpec.Name == nil || *j.JobSpec.Name != name {
				return false
			}
		}
		return true
	}, nil
}

// Cancel implements iri.Compute. Canceling a finished job does nothing
// and succeeds.
func (c *Compute) Cancel(ctx context.Context, p principal.Principal, resourceID, jobID string) error {
	if _, err := c.resource(resourceID); err != nil {
		return err
	}
	src, _, err := c.find(ctx, p, resourceID, jobID, false)
	if err != nil {
		return err
	}
	if s := Status(src, nil, ""); Terminal(s.State) {
		return nil
	}
	if err := c.o.Schedd.Remove(ctx, p.LocalUser, []string{jobID}, "canceled through the IRI API"); err != nil {
		var refused *htcondor.JobActionRefusedError
		if errors.As(err, &refused) {
			// Gone between the read and the remove: it finished.
			return nil
		}
		return fmt.Errorf("removing job %s: %w", jobID, err)
	}
	return nil
}

// guardLookups is the idempotency guard's view: the live queue from the
// schedd as the caller (ctx carries the caller's credentials), history
// from the mirror.
type guardLookups struct{ c *Compute }

func (g guardLookups) Queue(ctx context.Context, constraint string, attrs []string, limit int) ([]*classad.ClassAd, error) {
	u, _ := ctx.Value(userKey{}).(string)
	if u == "" {
		return nil, errors.New("cecompute: no local user for the queue lookup")
	}
	return g.c.o.Schedd.Query(ctx, u, sourceOnly(constraint), attrs, limit)
}

func (g guardLookups) History(ctx context.Context, constraint string, attrs []string, limit int) ([]*classad.ClassAd, error) {
	ads, err := g.c.o.Mirror.Query(ctx, TableHistory, sourceOnly(constraint), attrs, limit)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", idempotency.ErrHistoryUnavailable, err)
	}
	return ads, nil
}

func (g guardLookups) HistoryConfigured() bool { return true }

// sourceOnly narrows a guard constraint to source jobs. The router copies
// IdempotencyKey into the routed job, which has a different id.
func sourceOnly(constraint string) string {
	return "(" + constraint + ") && RoutedFromJobId =?= undefined"
}

// userKey carries the caller's local user to the guard's queue lookup.
type userKey struct{}

func withUser(ctx context.Context, localUser string) context.Context {
	return context.WithValue(ctx, userKey{}, localUser)
}

// ConnSchedd is Schedd over a condor.Conn: every call presents the local
// user's token and nothing that identifies the server.
type ConnSchedd struct {
	Conn *condor.Conn
}

// asUser waits for room for one schedd operation (EnterSchedd) and
// returns the user's context, the schedd and the function that ends the
// operation.
func (s ConnSchedd) asUser(ctx context.Context, localUser string) (context.Context, *htcondor.Schedd, func(), error) {
	done, err := s.Conn.EnterSchedd(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	uctx, err := s.Conn.AsUser(ctx, localUser)
	if err == nil {
		var sd *htcondor.Schedd
		if sd, err = s.Conn.Schedd(ctx); err == nil {
			return uctx, sd, done, nil
		}
	}
	done()
	return nil, nil, nil, err
}

// Submit implements Schedd.
func (s ConnSchedd) Submit(ctx context.Context, owner string, ad *classad.ClassAd) (cluster int, err error) {
	uctx, sd, done, err := s.asUser(ctx, owner)
	if err != nil {
		return 0, err
	}
	defer done()
	q, err := htcondor.NewQmgmtConnection(uctx, sd.Address())
	if err != nil {
		return 0, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = q.AbortTransaction(uctx)
		}
		if cerr := q.Close(); cerr != nil && err == nil {
			err = cerr
		}
	}()
	if err := q.SetEffectiveOwner(uctx, owner); err != nil {
		return 0, err
	}
	cluster, err = q.NewCluster(uctx)
	if err != nil {
		return 0, err
	}
	ad.InsertAttr("ClusterId", int64(cluster))
	ad.InsertAttr("ProcId", 0)
	if err := q.SendClusterAttributes(uctx, cluster, ad); err != nil {
		return 0, err
	}
	proc, err := q.NewProc(uctx, cluster)
	if err != nil {
		return 0, err
	}
	if err := q.SendProcAttributes(uctx, cluster, proc, ad, ad); err != nil {
		return 0, err
	}
	if err := q.CommitTransaction(uctx); err != nil {
		return 0, err
	}
	committed = true
	return cluster, nil
}

// Query implements Schedd.
func (s ConnSchedd) Query(ctx context.Context, localUser, constraint string, attrs []string, limit int) ([]*classad.ClassAd, error) {
	uctx, sd, done, err := s.asUser(ctx, localUser)
	if err != nil {
		return nil, err
	}
	defer done()
	ads, _, err := sd.QueryWithOptions(uctx, constraint, &htcondor.QueryOptions{Limit: limit, Projection: attrs, FetchOpts: htcondor.FetchIncludeClusterAd})
	return ads, err
}

// Remove implements Schedd.
func (s ConnSchedd) Remove(ctx context.Context, localUser string, ids []string, reason string) error {
	uctx, sd, done, err := s.asUser(ctx, localUser)
	if err != nil {
		return err
	}
	defer done()
	_, err = sd.RemoveJobsByID(uctx, ids, reason)
	return err
}

// Name implements Schedd.
func (s ConnSchedd) Name() string {
	sd, err := s.Conn.Schedd(context.Background())
	if err != nil {
		return ""
	}
	return sd.Name()
}

// ConnMirror is Mirror over a condor.Conn's htcondordb locator, read as
// the server's own account.
type ConnMirror struct {
	Conn *condor.Conn
}

// Query implements Mirror.
func (m ConnMirror) Query(ctx context.Context, table, constraint string, attrs []string, limit int) ([]*classad.ClassAd, error) {
	loc := m.Conn.Mirror()
	if loc == nil {
		return nil, errors.New("no htcondordb mirror is configured")
	}
	done, err := m.Conn.MirrorGate().Enter(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	dbc, release, _, err := loc.Client(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	rows, err := dbc.QueryRawProject(ctx, table, constraint, attrs, limit)
	if err != nil {
		return nil, err
	}
	ads := make([]*classad.ClassAd, 0, len(rows))
	for _, r := range rows {
		ad, err := classad.ParseOld(r)
		if err != nil {
			return nil, fmt.Errorf("parsing a %s row: %w", table, err)
		}
		ads = append(ads, ad)
	}
	return ads, nil
}
