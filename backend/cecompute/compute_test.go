package cecompute

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	htcondor "github.com/htcondor/golang-htcondor"

	"github.com/bbockelm/htcondor-iri/api"
	"github.com/bbockelm/htcondor-iri/iri"
	"github.com/bbockelm/htcondor-iri/principal"
)

// match evaluates a constraint against ads, as a schedd or htcondordb does.
func match(ads []*classad.ClassAd, constraint string, limit int) ([]*classad.ClassAd, error) {
	expr, err := classad.ParseExpr(constraint)
	if err != nil {
		return nil, err
	}
	var out []*classad.ClassAd
	for _, a := range ads {
		if b, err := expr.Eval(a).BoolValue(); err == nil && b {
			out = append(out, a)
			if limit > 0 && len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}

type fakeSchedd struct {
	mu        sync.Mutex
	queue     []*classad.ClassAd
	next      int
	submits   int
	removes   []string
	removeErr error
	queryErr  error
	block     chan struct{} // when set, Submit waits for it
	entered   chan struct{} // closed when a blocked Submit starts
}

func (s *fakeSchedd) Submit(_ context.Context, owner string, ad *classad.ClassAd) (int, error) {
	if s.block != nil {
		close(s.entered)
		<-s.block
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.next++
	s.submits++
	cp := cloneAd(ad)
	cp.InsertAttr("ClusterId", int64(s.next))
	cp.InsertAttr("ProcId", 0)
	cp.InsertAttrString("Owner", owner)
	cp.InsertAttr("JobStatus", 1)
	s.queue = append(s.queue, cp)
	return s.next, nil
}

func (s *fakeSchedd) Query(_ context.Context, _ string, constraint string, _ []string, limit int) ([]*classad.ClassAd, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.queryErr != nil {
		return nil, s.queryErr
	}
	return match(s.queue, constraint, limit)
}

func (s *fakeSchedd) Remove(_ context.Context, _ string, ids []string, _ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.removes = append(s.removes, ids...)
	return s.removeErr
}

func (s *fakeSchedd) Name() string { return "ce.test" }

type fakeMirror struct {
	mu     sync.Mutex
	tables map[string][]*classad.ClassAd
	err    error
	calls  int
}

func (m *fakeMirror) Query(_ context.Context, table, constraint string, _ []string, limit int) ([]*classad.ClassAd, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls++
	if m.err != nil {
		return nil, m.err
	}
	return match(m.tables[table], constraint, limit)
}

func (m *fakeMirror) add(table string, ads ...*classad.ClassAd) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.tables == nil {
		m.tables = map[string][]*classad.ClassAd{}
	}
	m.tables[table] = append(m.tables[table], ads...)
}

// fakeRoutes accepts the queues in routes; keepNodes says whether the
// routed job keeps the source's HostNumber (packaged routes set 1).
// SMPGranularity passes through, and WantWholeNode becomes WholeNodes, as
// in the CE's router defaults.
type fakeRoutes struct {
	mu        sync.Mutex
	routes    map[string]string // queue -> route name
	keepNodes bool
	owners    []string
	routeRuns int
}

func (r *fakeRoutes) Match(_ context.Context, ad *classad.ClassAd) (RouteMatch, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	o, _ := ad.EvaluateAttrString("Owner")
	r.owners = append(r.owners, o)
	q, _ := ad.EvaluateAttrString("queue")
	m := RouteMatch{Routes: []string{"Slurm_debug", "Slurm_short"}}
	if name, ok := r.routes[q]; ok {
		m.Route, m.Candidates = name, 1
	}
	return m, nil
}

func (r *fakeRoutes) Route(_ context.Context, ad *classad.ClassAd) (*classad.ClassAd, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.routeRuns++
	out := classad.New()
	n := int64(1)
	if r.keepNodes {
		if v, ok := ad.EvaluateAttrInt("HostNumber"); ok {
			n = v
		}
	}
	out.InsertAttr("HostNumber", n)
	if v, ok := ad.EvaluateAttrInt("SMPGranularity"); ok {
		out.InsertAttr("SMPGranularity", v)
	}
	if v, ok := ad.EvaluateAttrBool("WantWholeNode"); ok {
		out.InsertAttrBool("WholeNodes", v)
	}
	return out, nil
}

type rig struct {
	c      *Compute
	schedd *fakeSchedd
	mirror *fakeMirror
	routes *fakeRoutes
}

var (
	alice = principal.Principal{LocalUser: "alice"}
	bob   = principal.Principal{LocalUser: "bob"}
	now   = time.Unix(1797000000, 0)
)

func newRig(t *testing.T, mod func(*Options)) *rig {
	t.Helper()
	r := &rig{schedd: &fakeSchedd{}, mirror: &fakeMirror{}, routes: &fakeRoutes{routes: map[string]string{"debug": "Slurm_debug"}, keepNodes: true}}
	o := Options{
		Resources: []Resource{{ID: "rid", Queue: "debug"}, {ID: "nosuch", Queue: "nosuch"}},
		Roots:     []string{"/home"},
		UIDDomain: "users.htcondor.org",
		Schedd:    r.schedd, Mirror: r.mirror, Routes: r.routes,
		HomeDir: func(u string) (string, error) { return "/home/" + u, nil },
		Now:     func() time.Time { return now },
	}
	if mod != nil {
		mod(&o)
	}
	c, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	r.c = c
	return r
}

func iriErr(t *testing.T, err error) *iri.Error {
	t.Helper()
	var ie *iri.Error
	if !errors.As(err, &ie) {
		t.Fatalf("err = %v, want an *iri.Error", err)
	}
	return ie
}

func TestSubmit(t *testing.T) {
	r := newRig(t, nil)
	res, err := r.c.Submit(context.Background(), alice, "rid", specOf(t, `{"executable":"/bin/date","directory":"/home/alice/w"}`), "")
	if err != nil {
		t.Fatal(err)
	}
	if res.Job.Id != "1.0" || res.Job.Status.State != api.JobStateQueued || res.IdempotencyReply != "" {
		t.Errorf("result = %+v %+v", res, res.Job.Status)
	}
	if r.schedd.submits != 1 {
		t.Fatalf("submits = %d", r.schedd.submits)
	}
	if len(r.routes.owners) != 1 || r.routes.owners[0] != "alice" {
		t.Errorf("the route check saw Owner %q: the router ignores jobs without one", r.routes.owners)
	}
	ad := r.schedd.queue[0]
	for attr, want := range map[string]any{"Cmd": "/bin/bash", "queue": "debug", "Iwd": "/home/alice/w", "IriResource": "rid", "JobUniverse": int64(5)} {
		var got any
		switch want.(type) {
		case string:
			got, _ = ad.EvaluateAttrString(attr)
		case int64:
			got, _ = ad.EvaluateAttrInt(attr)
		}
		if got != want {
			t.Errorf("submitted %s = %v, want %v", attr, got, want)
		}
	}
	if r.routes.routeRuns != 0 {
		t.Error("a one-node job ran the full route")
	}
}

func TestSubmitNoRoute(t *testing.T) {
	r := newRig(t, nil)
	_, err := r.c.Submit(context.Background(), alice, "nosuch", specOf(t, `{"executable":"/bin/date"}`), "")
	ie := iriErr(t, err)
	if ie.Status != 422 || ie.InvalidParams[0].Name != "attributes.queue_name" {
		t.Errorf("err = %d %+v %s", ie.Status, ie.InvalidParams, ie.Detail)
	}
	if r.schedd.submits != 0 {
		t.Error("a job no route accepts was submitted")
	}
}

func TestSubmitMultiNode(t *testing.T) {
	spec := `{"executable":"/bin/date","resources":{"node_count":2}}`

	r := newRig(t, nil)
	r.routes.keepNodes = false
	_, err := r.c.Submit(context.Background(), alice, "rid", specOf(t, spec), "")
	ie := iriErr(t, err)
	if ie.Status != 501 || ie.InvalidParams[0].Name != "resources.node_count" || r.schedd.submits != 0 {
		t.Errorf("route drops HostNumber: %d %+v %s, submits %d", ie.Status, ie.InvalidParams, ie.Detail, r.schedd.submits)
	}

	r = newRig(t, nil)
	if _, err := r.c.Submit(context.Background(), alice, "rid", specOf(t, spec), ""); err != nil || r.schedd.submits != 1 || r.routes.routeRuns != 1 {
		t.Errorf("route keeps HostNumber: %v, submits %d, route runs %d", err, r.schedd.submits, r.routes.routeRuns)
	}

	// Shared nodes, processes even across them: --ntasks-per-node carries
	// the layout, but BLAHP also writes -N HostNumber, so the route must
	// keep it.
	shared := `{"executable":"/bin/date","resources":{"node_count":2,"processes_per_node":2,"exclusive_node_use":false}}`
	uneven := `{"executable":"/bin/date","resources":{"node_count":2,"process_count":3,"exclusive_node_use":false}}`
	r = newRig(t, nil)
	r.routes.keepNodes = false
	for name, s := range map[string]string{"even": shared, "uneven": uneven} {
		_, err = r.c.Submit(context.Background(), alice, "rid", specOf(t, s), "")
		if ie := iriErr(t, err); ie.Status != 501 || ie.InvalidParams[0].Name != "resources.node_count" {
			t.Errorf("%s, shared, packaged route: %d %+v %s", name, ie.Status, ie.InvalidParams, ie.Detail)
		}
	}
	if r.schedd.submits != 0 {
		t.Errorf("shared, packaged route: submits %d", r.schedd.submits)
	}
	r = newRig(t, nil)
	for name, s := range map[string]string{"even": shared, "uneven": uneven} {
		if _, err := r.c.Submit(context.Background(), alice, "rid", specOf(t, s), ""); err != nil {
			t.Errorf("%s, shared, route keeps HostNumber: %v", name, err)
		}
	}
	if r.schedd.submits != 2 {
		t.Errorf("shared, route keeps HostNumber: submits %d", r.schedd.submits)
	}

	r = newRig(t, func(o *Options) { o.MultiNode = MultiNodeYes })
	r.routes.keepNodes = false
	if _, err := r.c.Submit(context.Background(), alice, "rid", specOf(t, spec), ""); err != nil || r.routes.routeRuns != 0 {
		t.Errorf("IRI_CE_MULTINODE=yes: %v, route runs %d", err, r.routes.routeRuns)
	}
}

func TestSubmitIdempotency(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	spec := specOf(t, `{"executable":"/bin/date"}`)
	first, err := r.c.Submit(ctx, alice, "rid", spec, "k1")
	if err != nil || first.IdempotencyReply != "miss" {
		t.Fatalf("first: %+v %v", first, err)
	}
	if v, _ := r.schedd.queue[0].EvaluateAttrString("IdempotencyKey"); v == "" {
		t.Fatal("the submitted job does not carry the key")
	}
	// The mirror has the source job and its routed copy, which carries
	// the key too.
	src := cloneAd(r.schedd.queue[0])
	routed := cloneAd(src)
	routed.InsertAttr("ClusterId", int64(2))
	routed.InsertAttrString("RoutedFromJobId", "1.0")
	r.mirror.add(TableJobs, routed, src)
	r.schedd.mu.Lock()
	r.schedd.queue = append([]*classad.ClassAd{routed}, r.schedd.queue...)
	r.schedd.mu.Unlock()

	again, err := r.c.Submit(ctx, alice, "rid", spec, "k1")
	if err != nil || again.IdempotencyReply != "hit" || again.Job.Id != "1.0" {
		t.Fatalf("replay: %+v %v", again, err)
	}
	_, err = r.c.Submit(ctx, alice, "rid", specOf(t, `{"executable":"/bin/hostname"}`), "k1")
	if ie := iriErr(t, err); ie.Status != 422 {
		t.Errorf("other body: %d %s", ie.Status, ie.Detail)
	}
	// A key belongs to its user.
	if res, err := r.c.Submit(ctx, bob, "rid", spec, "k1"); err != nil || res.IdempotencyReply != "miss" {
		t.Errorf("bob with alice's key: %+v %v", res, err)
	}
	if r.schedd.submits != 2 {
		t.Errorf("submits = %d, want 2", r.schedd.submits)
	}

	// After a restart the guard's memory is gone; the queue answers, and
	// the routed copy must not be taken for the job.
	r2 := newRig(t, nil)
	r2.schedd.queue, r2.mirror.tables = r.schedd.queue, r.mirror.tables
	again, err = r2.c.Submit(ctx, alice, "rid", spec, "k1")
	if err != nil || again.IdempotencyReply != "hit" || again.Job.Id != "1.0" {
		t.Errorf("replay after restart: %+v %v", again, err)
	}

	_, err = r.c.Submit(ctx, alice, "rid", spec, "bad\x01key")
	if ie := iriErr(t, err); ie.Status != 400 {
		t.Errorf("bad key: %d", ie.Status)
	}
	r.mirror.err = errors.New("down")
	_, err = r.c.Submit(ctx, alice, "rid", spec, "k2")
	if ie := iriErr(t, err); ie.Status != 503 {
		t.Errorf("history unavailable: %d %s", ie.Status, ie.Detail)
	}
}

func TestSubmitIdempotencyInFlight(t *testing.T) {
	r := newRig(t, nil)
	r.schedd.block, r.schedd.entered = make(chan struct{}), make(chan struct{})
	spec := specOf(t, `{"executable":"/bin/date"}`)
	done := make(chan error)
	go func() {
		_, err := r.c.Submit(context.Background(), alice, "rid", spec, "k")
		done <- err
	}()
	<-r.schedd.entered
	_, err := r.c.Submit(context.Background(), alice, "rid", spec, "k")
	ie := iriErr(t, err)
	if ie.Status != 409 || ie.Header.Get("Retry-After") == "" {
		t.Errorf("in flight: %d %v", ie.Status, ie.Header)
	}
	close(r.schedd.block)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// seed puts one of alice's finished jobs, routed into Slurm, in the
// mirror's history.
func seed(t *testing.T, r *rig) {
	t.Helper()
	r.mirror.add(TableHistory,
		mustAd(t, `[ClusterId = 7; ProcId = 0; Owner = "alice"; IriJob = true; IriResource = "rid"; JobStatus = 4; ExitCode = 0; CompletionDate = 1796999000; EnteredHistoryTime = 1796999000]`),
		mustAd(t, `[ClusterId = 8; ProcId = 0; Owner = "alice"; IriJob = true; RoutedFromJobId = "7.0"; JobStatus = 4; RouteName = "Slurm_debug"; GridJobId = "batch slurm sb slurm/20261211/42"; EnteredHistoryTime = 1796999000]`),
		mustAd(t, `[ClusterId = 2; ProcId = 0; Owner = "alice"; IriJob = true; IriResource = "rid"; JobStatus = 4; ExitCode = 1; EnteredHistoryTime = 1790000000]`),
	)
	r.mirror.add(TableJobs,
		mustAd(t, `[ClusterId = 9; ProcId = 0; Owner = "alice"; IriJob = true; IriResource = "rid"; JobStatus = 2; RoutedToJobId = "10.0"]`),
		mustAd(t, `[ClusterId = 10; ProcId = 0; Owner = "alice"; IriJob = true; RoutedFromJobId = "9.0"; JobStatus = 2; GridJobId = "batch slurm sb slurm/20261211/43"]`),
		mustAd(t, `[ClusterId = 11; ProcId = 0; Owner = "bob"; IriJob = true; IriResource = "rid"; JobStatus = 1]`),
		mustAd(t, `[ClusterId = 12; ProcId = 0; Owner = "alice"; JobStatus = 1]`), // not an IRI job
	)
}

func TestGet(t *testing.T) {
	r := newRig(t, nil)
	seed(t, r)
	ctx := context.Background()
	j, err := r.c.Get(ctx, alice, "rid", "7.0", iri.JobQuery{})
	if err != nil {
		t.Fatal(err)
	}
	meta := *j.Status.MetaData
	if j.Status.State != api.JobStateCompleted || meta["batch_job_id"] != "42" || meta["routed_job_id"] != "8.0" || meta["route"] != "Slurm_debug" {
		t.Errorf("7.0 = %s %v", j.Status.State, meta)
	}
	for _, tc := range []struct {
		who principal.Principal
		id  string
	}{{bob, "7.0"}, {alice, "11.0"}, {alice, "12.0"}, {alice, "8.0"}, {alice, "x"}, {alice, "99.0"}} {
		if _, err := r.c.Get(ctx, tc.who, "rid", tc.id, iri.JobQuery{}); iriErr(t, err).Status != 404 {
			t.Errorf("%s reading %s: %v, want 404", tc.who.LocalUser, tc.id, err)
		}
	}
	if _, err := r.c.Get(ctx, alice, "other", "7.0", iri.JobQuery{}); iriErr(t, err).Status != 404 {
		t.Error("an unknown resource is not 404")
	}
}

// TestGetFallsBackToSchedd: a job the mirror has not seen yet, or a
// mirror that is down, is read from the schedd.
func TestGetFallsBackToSchedd(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	res, err := r.c.Submit(ctx, alice, "rid", specOf(t, `{"executable":"/bin/date"}`), "")
	if err != nil {
		t.Fatal(err)
	}
	if j, err := r.c.Get(ctx, alice, "rid", res.Job.Id, iri.JobQuery{}); err != nil || j.Status.State != api.JobStateQueued {
		t.Errorf("not yet mirrored: %+v %v", j, err)
	}
	r.mirror.err = errors.New("down")
	if _, err := r.c.Get(ctx, alice, "rid", res.Job.Id, iri.JobQuery{}); err != nil {
		t.Errorf("mirror down: %v", err)
	}
	if _, err := r.c.Get(ctx, bob, "rid", res.Job.Id, iri.JobQuery{}); iriErr(t, err).Status != 404 {
		t.Error("the schedd fallback ignores ownership")
	}
	r.schedd.queryErr = errors.New("also down")
	if _, err := r.c.Get(ctx, alice, "rid", res.Job.Id, iri.JobQuery{}); err == nil {
		t.Error("both down still answered")
	}
}

func TestList(t *testing.T) {
	r := newRig(t, nil)
	seed(t, r)
	ctx := context.Background()
	ids := func(js []api.Job) (out []string) {
		for _, j := range js {
			out = append(out, j.Id+":"+string(j.Status.State))
		}
		return out
	}
	eq := func(name string, got []api.Job, err error, want ...string) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		g := ids(got)
		if len(g) != len(want) {
			t.Errorf("%s = %v, want %v", name, g, want)
			return
		}
		for i := range g {
			if g[i] != want[i] {
				t.Errorf("%s = %v, want %v", name, g, want)
				return
			}
		}
	}
	js, err := r.c.List(ctx, alice, "rid", iri.JobQuery{}, iri.Page{}, nil)
	eq("recent", js, err, "7.0:completed", "9.0:active")
	if js[1].Status.MetaData == nil || (*js[1].Status.MetaData)["batch_job_id"] != "43" {
		t.Errorf("live routed job not joined: %v", js[1].Status.MetaData)
	}
	js, err = r.c.List(ctx, alice, "rid", iri.JobQuery{Historical: true}, iri.Page{}, nil)
	eq("historical", js, err, "2.0:failed", "7.0:completed", "9.0:active")
	js, err = r.c.List(ctx, alice, "rid", iri.JobQuery{Historical: true}, iri.Page{Offset: 1, Limit: 1}, nil)
	eq("page", js, err, "7.0:completed")
	js, err = r.c.List(ctx, alice, "rid", iri.JobQuery{Historical: true}, iri.Page{}, map[string]any{"state": []any{"failed", "active"}})
	eq("state filter", js, err, "2.0:failed", "9.0:active")
	js, err = r.c.List(ctx, bob, "rid", iri.JobQuery{}, iri.Page{}, nil)
	eq("bob", js, err, "11.0:queued")
	js, err = r.c.List(ctx, alice, "nosuch", iri.JobQuery{Historical: true}, iri.Page{}, nil)
	eq("other resource", js, err)
	if _, err := r.c.List(ctx, alice, "rid", iri.JobQuery{}, iri.Page{}, map[string]any{"owner": "bob"}); iriErr(t, err).Status != 422 {
		t.Error("an unknown filter was accepted")
	}
}

func TestCancel(t *testing.T) {
	r := newRig(t, nil)
	seed(t, r)
	ctx := context.Background()
	if err := r.c.Cancel(ctx, alice, "rid", "9.0"); err != nil || len(r.schedd.removes) != 1 || r.schedd.removes[0] != "9.0" {
		t.Errorf("running: %v, removes %v", err, r.schedd.removes)
	}
	if err := r.c.Cancel(ctx, alice, "rid", "7.0"); err != nil || len(r.schedd.removes) != 1 {
		t.Errorf("finished: %v, removes %v", err, r.schedd.removes)
	}
	if err := r.c.Cancel(ctx, bob, "rid", "9.0"); iriErr(t, err).Status != 404 || len(r.schedd.removes) != 1 {
		t.Errorf("bob canceling alice's job: %v", err)
	}
	r.schedd.removeErr = &htcondor.JobActionRefusedError{Results: &htcondor.JobActionResults{}}
	if err := r.c.Cancel(ctx, alice, "rid", "9.0"); err != nil {
		t.Errorf("finished between read and remove: %v", err)
	}
	r.schedd.removeErr = errors.New("connection refused")
	if err := r.c.Cancel(ctx, alice, "rid", "9.0"); err == nil {
		t.Error("a failed remove succeeded")
	}
}

func TestUpdateRefused(t *testing.T) {
	r := newRig(t, nil)
	seed(t, r)
	_, err := r.c.Update(context.Background(), alice, "rid", "9.0", api.JobSpec{}, "")
	if iriErr(t, err).Status != 501 {
		t.Errorf("update: %v", err)
	}
	_, err = r.c.Update(context.Background(), bob, "rid", "9.0", api.JobSpec{}, "")
	if iriErr(t, err).Status != 404 {
		t.Errorf("bob's update: %v", err)
	}
}
