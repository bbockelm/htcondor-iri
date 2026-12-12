package apcompute

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bbockelm/htcondor-iri/api"
	"github.com/bbockelm/htcondor-iri/backend/jobspec"
	"github.com/bbockelm/htcondor-iri/iri"
	"github.com/bbockelm/htcondor-iri/principal"
)

const resID = "compute-1"

var (
	alice = principal.Principal{LocalUser: "alice", Provider: "test"}
	bob   = principal.Principal{LocalUser: "bob", Provider: "test"}
)

func ptr[T any](v T) *T { return &v }

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type env struct {
	f   *fakeCondor
	clk *clock
	b   *Backend
	opt Options
}

func newEnv(t *testing.T) *env {
	t.Helper()
	clk := &clock{t: time.Unix(1_800_000_000, 0)}
	f := newFake(clk.now)
	e := &env{f: f, clk: clk}
	e.opt = Options{
		ResourceID: resID,
		Schedd:     f,
		Mirror:     fakeMirror{f},
		AsUser:     asUser,
		Translate: jobspec.Options{
			Roots:            []string{"/tmp", "/home"},
			QueueNames:       []string{"debug", "default"},
			AccountAttribute: "ProjectName",
			Exclusive:        jobspec.ExclusiveIgnore,
		},
		Projects: func(context.Context, principal.Principal) ([]string, error) {
			return []string{"interactive"}, nil
		},
		IdempotencyHistoryWindow: 24 * time.Hour,
		RecentWindow:             time.Hour,
		Now:                      clk.now,
	}
	e.b = e.restart(t)
	return e
}

// restart is a new Backend over the same schedd: a server restart, which
// forgets the idempotency guard's in-process claims.
func (e *env) restart(t *testing.T) *Backend {
	t.Helper()
	b, err := New(e.opt)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func echoSpec(msg string) api.JobSpec {
	return api.JobSpec{
		Executable: ptr("/bin/echo"),
		Arguments:  &[]string{msg},
		Directory:  ptr("/tmp"),
		StdoutPath: ptr("out.log"),
		Resources:  &api.ResourceSpec{NodeCount: ptr(1), Memory: ptr(268435456), ExclusiveNodeUse: ptr(false)},
		Attributes: &api.JobAttributes{Duration: ptr(600), QueueName: ptr("debug"), Account: ptr("interactive")},
	}
}

func wantStatus(t *testing.T, err error, status int) *iri.Error {
	t.Helper()
	var e *iri.Error
	if !errors.As(err, &e) {
		t.Fatalf("err = %v, want an *iri.Error %d", err, status)
	}
	if e.Status != status {
		t.Fatalf("status = %d (%v), want %d", e.Status, e, status)
	}
	return e
}

func (e *env) submit(t *testing.T, p principal.Principal, spec api.JobSpec, key string) iri.JobResult {
	t.Helper()
	res, err := e.b.Submit(context.Background(), p, resID, spec, key)
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	return res
}

func (e *env) get(t *testing.T, p principal.Principal, id string, historical bool) (api.Job, error) {
	t.Helper()
	return e.b.Get(context.Background(), p, resID, id, iri.JobQuery{Historical: historical})
}

func TestSubmitOwnershipAndGet(t *testing.T) {
	e := newEnv(t)
	res := e.submit(t, alice, echoSpec("hi"), "")
	if res.IdempotencyReply != "" {
		t.Errorf("reply %q without a key", res.IdempotencyReply)
	}
	if res.Job.Id != "101.0" || res.Job.Status.State != api.JobStateQueued {
		t.Fatalf("job = %+v", res.Job)
	}
	ad, _ := e.f.find("101.0")
	if o, _ := ad.EvaluateAttrString("Owner"); o != "alice" {
		t.Errorf("Owner = %q, want alice", o)
	}
	if is, _ := ad.EvaluateAttrBool("IriJob"); !is {
		t.Error("IriJob is not set")
	}

	j, err := e.get(t, alice, "101.0", false)
	if err != nil || j.Status.State != api.JobStateQueued || j.JobSpec != nil {
		t.Fatalf("alice's get = %+v, %v", j, err)
	}
	if (*j.Status.MetaData)["schedd"] != "schedd@ap.test" {
		t.Errorf("meta = %v", *j.Status.MetaData)
	}
	j, err = e.b.Get(context.Background(), alice, resID, "101.0", iri.JobQuery{Historical: true, IncludeSpec: true})
	if err != nil || j.JobSpec == nil || !reflect.DeepEqual(*j.JobSpec, echoSpec("hi")) {
		t.Errorf("include_spec: %+v, %v", j.JobSpec, err)
	}

	// Both directions: bob cannot see alice's job, and sees his own.
	_, err = e.get(t, bob, "101.0", true)
	_ = wantStatus(t, err, http.StatusNotFound)
	e.submit(t, bob, echoSpec("bob"), "")
	if _, err := e.get(t, bob, "102.0", true); err != nil {
		t.Errorf("bob's own job: %v", err)
	}
	_, err = e.get(t, alice, "102.0", true)
	_ = wantStatus(t, err, http.StatusNotFound)

	jobs, err := e.b.List(context.Background(), alice, resID, iri.JobQuery{}, iri.Page{Limit: 100}, nil)
	if err != nil || len(jobs) != 1 || jobs[0].Id != "101.0" {
		t.Errorf("alice's list = %+v, %v", jobs, err)
	}
}

func TestNonIriJobsAreInvisible(t *testing.T) {
	e := newEnv(t)
	e.f.add(`[ClusterId=50; ProcId=0; Owner="alice"; JobStatus=1]`)                                      // condor_submit
	e.f.add(`[ClusterId=51; ProcId=0; Owner="alice"; JobStatus=1; IriTask=true]`)                        // a task job
	e.f.add(`[ClusterId=52; ProcId=0; Owner="Alice"; JobStatus=1; IriJob=true]`)                         // case differs
	e.f.add(`[ClusterId=53; ProcId=0; Owner="alice"; JobStatus=1; IriJob=true; EnteredCurrentStatus=1]`) // hers
	for _, id := range []string{"50.0", "51.0", "52.0"} {
		_, err := e.get(t, alice, id, true)
		_ = wantStatus(t, err, http.StatusNotFound)
	}
	if _, err := e.get(t, alice, "53.0", true); err != nil {
		t.Errorf("53.0: %v", err)
	}
	jobs, err := e.b.List(context.Background(), alice, resID, iri.JobQuery{Historical: true}, iri.Page{Limit: 100}, nil)
	if err != nil || len(jobs) != 1 || jobs[0].Id != "53.0" {
		t.Errorf("list = %+v, %v", jobs, err)
	}
}

func TestBadIDsAndResource(t *testing.T) {
	e := newEnv(t)
	e.submit(t, alice, echoSpec("x"), "")
	for _, id := range []string{"abc", "101", "101.x", "0101.0", "-1.0", "101.0.0", "101.-1", ""} {
		_, err := e.get(t, alice, id, true)
		_ = wantStatus(t, err, http.StatusNotFound)
	}
	_, err := e.b.Get(context.Background(), alice, "other", "101.0", iri.JobQuery{})
	_ = wantStatus(t, err, http.StatusNotFound)
	_, err = e.b.Submit(context.Background(), alice, "other", echoSpec("x"), "")
	_ = wantStatus(t, err, http.StatusNotFound)
}

func TestStatesThroughGet(t *testing.T) {
	e := newEnv(t)
	for i := 0; i < 5; i++ {
		e.submit(t, alice, echoSpec("x"), "")
	}
	e.f.finish("101.0", 0, 0)
	e.f.finish("102.0", 2, 0)
	e.f.finish("103.0", 0, 9)
	e.f.set("104.0", map[string]any{"JobStatus": 5, "HoldReasonCode": 13, "HoldReason": "Failed to transfer input"})
	if err := e.b.Cancel(context.Background(), alice, resID, "105.0"); err != nil {
		t.Fatal(err)
	}
	want := map[string]struct {
		state api.JobState
		exit  *int
		msg   string
	}{
		"101.0": {api.JobStateCompleted, ptr(0), "Exited with code 0"},
		"102.0": {api.JobStateFailed, ptr(2), "Exited with code 2"},
		"103.0": {api.JobStateFailed, nil, "Killed by signal 9"},
		"104.0": {api.JobStateHeld, nil, "Failed to transfer input"},
		"105.0": {api.JobStateCanceled, nil, "Canceled: " + reasonCancel},
	}
	for id, w := range want {
		// historical=false, as the toolkit always sends: finished jobs
		// within the recent window must still answer.
		j, err := e.get(t, alice, id, false)
		if err != nil {
			t.Errorf("%s: %v", id, err)
			continue
		}
		if j.Status.State != w.state || *j.Status.Message != w.msg || !reflect.DeepEqual(j.Status.ExitCode, w.exit) {
			t.Errorf("%s: state=%s msg=%q exit=%v, want %s %q %v", id, j.Status.State, *j.Status.Message, j.Status.ExitCode, w.state, w.msg, w.exit)
		}
	}
}

func TestRecentWindow(t *testing.T) {
	e := newEnv(t)
	e.submit(t, alice, echoSpec("x"), "")
	e.f.finish("101.0", 1, 0)
	e.clk.advance(30 * time.Minute)
	if _, err := e.get(t, alice, "101.0", false); err != nil {
		t.Fatalf("within the window: %v", err)
	}
	jobs, _ := e.b.List(context.Background(), alice, resID, iri.JobQuery{}, iri.Page{Limit: 10}, nil)
	if len(jobs) != 1 {
		t.Errorf("list within the window = %d jobs", len(jobs))
	}
	e.clk.advance(time.Hour)
	_, err := e.get(t, alice, "101.0", false)
	_ = wantStatus(t, err, http.StatusNotFound)
	if j, err := e.get(t, alice, "101.0", true); err != nil || j.Status.State != api.JobStateFailed {
		t.Errorf("historical=true: %+v %v", j, err)
	}
	jobs, _ = e.b.List(context.Background(), alice, resID, iri.JobQuery{}, iri.Page{Limit: 10}, nil)
	if len(jobs) != 0 {
		t.Errorf("list past the window = %d jobs", len(jobs))
	}
	jobs, _ = e.b.List(context.Background(), alice, resID, iri.JobQuery{Historical: true}, iri.Page{Limit: 10}, nil)
	if len(jobs) != 1 {
		t.Errorf("historical list = %d jobs", len(jobs))
	}
}

func TestMirrorLagAndOutage(t *testing.T) {
	e := newEnv(t)
	e.submit(t, alice, echoSpec("x"), "")
	e.f.unmirrored["101.0"] = true
	before := e.f.scheddRead
	if j, err := e.get(t, alice, "101.0", false); err != nil || j.Status.State != api.JobStateQueued {
		t.Fatalf("a job the mirror has not seen: %+v %v", j, err)
	}
	if e.f.scheddRead == before {
		t.Error("the schedd was not asked for a job missing from the mirror")
	}

	// Mirrored: polling does not touch the schedd.
	delete(e.f.unmirrored, "101.0")
	before = e.f.scheddRead
	for i := 0; i < 5; i++ {
		if _, err := e.get(t, alice, "101.0", false); err != nil {
			t.Fatal(err)
		}
	}
	if e.f.scheddRead != before {
		t.Errorf("polling a mirrored job made %d schedd reads", e.f.scheddRead-before)
	}

	// Mirror down: the schedd answers, queue and history.
	e.f.mirrorErr = errors.New("htcondordb unreachable")
	e.submit(t, alice, echoSpec("y"), "")
	e.f.finish("101.0", 0, 0)
	if j, err := e.get(t, alice, "101.0", false); err != nil || j.Status.State != api.JobStateCompleted {
		t.Errorf("finished job with the mirror down: %+v %v", j, err)
	}
	if j, err := e.get(t, alice, "102.0", false); err != nil || j.Status.State != api.JobStateQueued {
		t.Errorf("queued job with the mirror down: %+v %v", j, err)
	}
	jobs, err := e.b.List(context.Background(), alice, resID, iri.JobQuery{}, iri.Page{Limit: 10}, nil)
	if err != nil || len(jobs) != 2 {
		t.Errorf("list with the mirror down = %+v %v", jobs, err)
	}
}

// List takes the queue from the schedd, so a job htcondordb has not seen
// yet is listed; history comes from htcondordb. With the schedd down the
// queue comes from htcondordb.
func TestListSources(t *testing.T) {
	e := newEnv(t)
	e.submit(t, alice, echoSpec("done"), "")
	e.f.finish("101.0", 0, 0)
	e.submit(t, alice, echoSpec("new"), "")
	e.f.unmirrored["102.0"] = true
	ids := func() []string {
		t.Helper()
		jobs, err := e.b.List(context.Background(), alice, resID, iri.JobQuery{Historical: true}, iri.Page{Limit: 10}, nil)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, j := range jobs {
			out = append(out, j.Id)
		}
		slices.Sort(out)
		return out
	}
	hist := e.f.scheddRead
	if got := ids(); !slices.Equal(got, []string{"101.0", "102.0"}) {
		t.Errorf("listed %v, want the unmirrored job too", got)
	}
	if e.f.scheddRead != hist+1 {
		t.Errorf("%d schedd reads for one list, want 1 (the queue)", e.f.scheddRead-hist)
	}

	// The schedd down: the queue from htcondordb, which lacks 102.0.
	e.f.scheddErr = errors.New("schedd unreachable")
	if got := ids(); !slices.Equal(got, []string{"101.0"}) {
		t.Errorf("listed %v with the schedd down", got)
	}
	// Both down: 503.
	e.f.mirrorErr = errors.New("htcondordb unreachable")
	_, err := e.b.List(context.Background(), alice, resID, iri.JobQuery{Historical: true}, iri.Page{Limit: 10}, nil)
	_ = wantStatus(t, err, http.StatusServiceUnavailable)
}

func TestExactSubmission(t *testing.T) {
	e := newEnv(t)
	script := "echo \"$(hostname)\"\nexit 3"
	spec := api.JobSpec{Executable: ptr("bash"), Arguments: &[]string{"-lc", script}, Directory: ptr("/home/alice")}
	res := e.submit(t, alice, spec, "")
	ad, _ := e.f.find(res.Job.Id)
	if st, _ := ad.EvaluateAttrInt("JobStatus"); st != 1 {
		t.Errorf("JobStatus after the edit and release = %d, want 1", st)
	}
	// The script reaches the job ad intact: $(...) unexpanded, and its
	// line break encoded for the decoding shell (no job attribute can
	// carry one).
	raw, _ := ad.EvaluateAttrString("Arguments")
	cmd, _ := ad.EvaluateAttrString("Cmd")
	if cmd != "/bin/sh" || !strings.Contains(raw, `echo "$(hostname)"\nexit 3`) || strings.ContainsAny(raw, "\n\r") {
		t.Errorf("Cmd = %q, Arguments = %q", cmd, raw)
	}
	if p, _ := ad.EvaluateAttrBool("IriPending"); p {
		t.Error("IriPending still true")
	}
	if len(e.f.edits) != 1 || len(e.f.acts) != 1 || !strings.HasPrefix(e.f.acts[0], "1 ") {
		t.Errorf("edits=%v acts=%v", e.f.edits, e.f.acts)
	}

	// A failed edit removes the half-made job and answers 503.
	e.f.editErr = errors.New("schedd went away")
	_, err := e.b.Submit(context.Background(), alice, resID, spec, "")
	_ = wantStatus(t, err, http.StatusServiceUnavailable)
	if ad, _ := e.f.find("102.0"); ad != nil {
		t.Error("the half-made job is still queued")
	}
}

func TestIdempotency(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	first := e.submit(t, alice, echoSpec("a"), "key-1")
	if first.IdempotencyReply != "miss" {
		t.Fatalf("first reply %q", first.IdempotencyReply)
	}
	ad, _ := e.f.find(first.Job.Id)
	if k, _ := ad.EvaluateAttrString("IdempotencyKey"); k != "key-1" {
		t.Errorf("IdempotencyKey = %q", k)
	}

	// Replay, same server: the claim answers.
	again := e.submit(t, alice, echoSpec("a"), "key-1")
	if again.IdempotencyReply != "hit" || again.Job.Id != first.Job.Id {
		t.Errorf("replay = %+v", again)
	}
	// Different body: 422.
	_, err := e.b.Submit(ctx, alice, resID, echoSpec("b"), "key-1")
	_ = wantStatus(t, err, http.StatusUnprocessableEntity)

	// Restarted server: the live queue answers (through the cluster ad).
	e.b = e.restart(t)
	again = e.submit(t, alice, echoSpec("a"), "key-1")
	if again.IdempotencyReply != "hit" || again.Job.Id != first.Job.Id {
		t.Errorf("replay after restart = %+v", again)
	}
	// The job leaves the queue; restarted again: the history answers.
	e.f.finish(first.Job.Id, 0, 0)
	e.b = e.restart(t)
	again = e.submit(t, alice, echoSpec("a"), "key-1")
	if again.IdempotencyReply != "hit" || again.Job.Id != first.Job.Id || again.Job.Status.State != api.JobStateCompleted {
		t.Errorf("replay from history = %+v", again)
	}
	_, err = e.b.Submit(ctx, alice, resID, echoSpec("b"), "key-1")
	_ = wantStatus(t, err, http.StatusUnprocessableEntity)

	// Keys are per account.
	if r := e.submit(t, bob, echoSpec("a"), "key-1"); r.IdempotencyReply != "miss" {
		t.Errorf("bob's key-1 = %q", r.IdempotencyReply)
	}
	if e.f.submits != 2 {
		t.Errorf("submits = %d, want 2", e.f.submits)
	}

	// A key the submit language cannot carry is the client's to fix.
	_, err = e.b.Submit(ctx, alice, resID, echoSpec("a"), "a$(b)")
	_ = wantStatus(t, err, http.StatusBadRequest)
}

func TestIdempotencyConcurrent(t *testing.T) {
	e := newEnv(t)
	gate, entered := make(chan struct{}), make(chan struct{}, 1)
	e.f.submitGate, e.f.submitEntered = gate, entered
	done := make(chan error, 1)
	go func() {
		_, err := e.b.Submit(context.Background(), alice, resID, echoSpec("a"), "key-c")
		done <- err
	}()
	// The first request holds the claim while its submit is gated.
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the first submit never reached the schedd")
	}
	_, err := e.b.Submit(context.Background(), alice, resID, echoSpec("a"), "key-c")
	ie := wantStatus(t, err, http.StatusConflict)
	if ie.Header.Get("Retry-After") == "" {
		t.Error("409 without Retry-After")
	}
	close(gate)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if e.f.submits != 1 {
		t.Errorf("submits = %d, want 1", e.f.submits)
	}
}

func TestIdempotencyWithoutHistory(t *testing.T) {
	e := newEnv(t)
	e.f.mirrorErr = errors.New("htcondordb down")
	_, err := e.b.Submit(context.Background(), alice, resID, echoSpec("a"), "key-x")
	ie := wantStatus(t, err, http.StatusServiceUnavailable)
	if ie.Header.Get("Retry-After") == "" {
		t.Error("503 without Retry-After")
	}
	if e.f.submits != 0 {
		t.Error("a keyed submit went through without its history check")
	}
	// Unkeyed submissions do not need the history.
	e.submit(t, alice, echoSpec("a"), "")

	e.opt.Mirror = nil
	b := e.restart(t)
	_, err = b.Submit(context.Background(), alice, resID, echoSpec("a"), "key-y")
	_ = wantStatus(t, err, http.StatusServiceUnavailable)
}

func TestCancel(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.submit(t, alice, echoSpec("a"), "")
	e.submit(t, alice, echoSpec("b"), "")

	_ = wantStatus(t, e.b.Cancel(ctx, bob, resID, "101.0"), http.StatusNotFound)
	_ = wantStatus(t, e.b.Cancel(ctx, alice, resID, "999.0"), http.StatusNotFound)
	if err := e.b.Cancel(ctx, alice, resID, "101.0"); err != nil {
		t.Fatal(err)
	}
	if j, _ := e.get(t, alice, "101.0", false); j.Status.State != api.JobStateCanceled {
		t.Errorf("after cancel: %s", j.Status.State)
	}
	// Canceling again, or canceling a finished job, succeeds and does
	// nothing.
	acts := len(e.f.acts)
	if err := e.b.Cancel(ctx, alice, resID, "101.0"); err != nil {
		t.Errorf("second cancel: %v", err)
	}
	e.f.finish("102.0", 0, 0)
	if err := e.b.Cancel(ctx, alice, resID, "102.0"); err != nil {
		t.Errorf("cancel of a completed job: %v", err)
	}
	if len(e.f.acts) != acts {
		t.Errorf("finished jobs were acted on: %v", e.f.acts[acts:])
	}
	if j, _ := e.get(t, alice, "102.0", false); j.Status.State != api.JobStateCompleted {
		t.Errorf("a completed job changed state on cancel: %s", j.Status.State)
	}
}

func TestUpdate(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.submit(t, alice, echoSpec("a"), "")

	spec := echoSpec("a")
	spec.Resources.Memory = ptr(1 << 30)
	spec.Attributes.Duration = ptr(1200)
	spec.Resources.CpuCoresPerProcess = ptr(4)
	res, err := e.b.Update(ctx, alice, resID, "101.0", spec, "")
	if err != nil {
		t.Fatal(err)
	}
	if res.Job.Id != "101.0" || res.Job.Status.State != api.JobStateQueued {
		t.Errorf("job = %+v", res.Job)
	}
	ad, _ := e.f.find("101.0")
	for k, want := range map[string]int64{"RequestMemory": 1024, "AllowedExecuteDuration": 1200, "RequestCpus": 4} {
		if v, _ := ad.EvaluateAttrInt(k); v != want {
			t.Errorf("%s = %d, want %d", k, v, want)
		}
	}
	if j, _ := e.b.Get(ctx, alice, resID, "101.0", iri.JobQuery{IncludeSpec: true}); j.JobSpec == nil || *j.JobSpec.Resources.Memory != 1<<30 {
		t.Errorf("job_spec not updated: %+v", j.JobSpec)
	}

	// Fields that cannot change.
	bad := echoSpec("b")
	ie := wantStatus(t, func() error { _, err := e.b.Update(ctx, alice, resID, "101.0", bad, ""); return err }(), http.StatusNotImplemented)
	if ie.InvalidParams[0].Name != "arguments" {
		t.Errorf("refusal names %v", ie.InvalidParams)
	}
	bad = spec
	bad.Resources = &api.ResourceSpec{NodeCount: ptr(1), Memory: ptr(1 << 30), ExclusiveNodeUse: ptr(true), CpuCoresPerProcess: ptr(4)}
	ie = wantStatus(t, func() error { _, err := e.b.Update(ctx, alice, resID, "101.0", bad, ""); return err }(), http.StatusNotImplemented)
	if ie.InvalidParams[0].Name != "resources.exclusive_node_use" {
		t.Errorf("refusal names %v", ie.InvalidParams)
	}

	// Keyed update: replay is a hit, another body a 422.
	spec2 := spec
	spec2.Attributes = &api.JobAttributes{Duration: ptr(1800), QueueName: ptr("debug"), Account: ptr("interactive")}
	r, err := e.b.Update(ctx, alice, resID, "101.0", spec2, "u-1")
	if err != nil || r.IdempotencyReply != "miss" {
		t.Fatalf("keyed update: %+v %v", r, err)
	}
	edits := len(e.f.edits)
	r, err = e.b.Update(ctx, alice, resID, "101.0", spec2, "u-1")
	if err != nil || r.IdempotencyReply != "hit" || len(e.f.edits) != edits {
		t.Errorf("replayed update: %+v %v (edits %d -> %d)", r, err, edits, len(e.f.edits))
	}
	_, err = e.b.Update(ctx, alice, resID, "101.0", spec, "u-1")
	_ = wantStatus(t, err, http.StatusUnprocessableEntity)

	// Someone else's job, and jobs no longer queued.
	_, err = e.b.Update(ctx, bob, resID, "101.0", spec, "")
	_ = wantStatus(t, err, http.StatusNotFound)
	e.f.set("101.0", map[string]any{"JobStatus": 2})
	_, err = e.b.Update(ctx, alice, resID, "101.0", spec, "")
	_ = wantStatus(t, err, http.StatusConflict)
	e.f.finish("101.0", 0, 0)
	_, err = e.b.Update(ctx, alice, resID, "101.0", spec, "")
	_ = wantStatus(t, err, http.StatusConflict)
	_, err = e.b.Update(ctx, alice, resID, "999.0", spec, "")
	_ = wantStatus(t, err, http.StatusNotFound)
}

func TestListFiltersAndPaging(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		s := echoSpec("x")
		if i%2 == 0 {
			s.Name = ptr("even")
		}
		e.submit(t, alice, s, "")
	}
	e.f.finish("101.0", 0, 0)
	e.f.finish("102.0", 1, 0)

	all, err := e.b.List(ctx, alice, resID, iri.JobQuery{}, iri.Page{Limit: 100}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, j := range all {
		ids = append(ids, j.Id)
	}
	if !reflect.DeepEqual(ids, []string{"105.0", "104.0", "103.0", "102.0", "101.0"}) {
		t.Errorf("order = %v", ids)
	}
	page, _ := e.b.List(ctx, alice, resID, iri.JobQuery{}, iri.Page{Offset: 1, Limit: 2}, nil)
	if len(page) != 2 || page[0].Id != "104.0" || page[1].Id != "103.0" {
		t.Errorf("page = %+v", page)
	}
	if past, _ := e.b.List(ctx, alice, resID, iri.JobQuery{}, iri.Page{Offset: 50, Limit: 2}, nil); len(past) != 0 {
		t.Errorf("past the end = %d", len(past))
	}

	cases := []struct {
		filters map[string]any
		want    []string
	}{
		{map[string]any{"state": "queued"}, []string{"105.0", "104.0", "103.0"}},
		{map[string]any{"state": []any{"completed", "failed"}}, []string{"102.0", "101.0"}},
		{map[string]any{"name": "even"}, []string{"105.0", "103.0", "101.0"}},
		{map[string]any{"name": "even", "state": "completed"}, []string{"101.0"}},
		{map[string]any{}, []string{"105.0", "104.0", "103.0", "102.0", "101.0"}},
	}
	for _, c := range cases {
		jobs, err := e.b.List(ctx, alice, resID, iri.JobQuery{}, iri.Page{Limit: 100}, c.filters)
		if err != nil {
			t.Errorf("%v: %v", c.filters, err)
			continue
		}
		var got []string
		for _, j := range jobs {
			got = append(got, j.Id)
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%v = %v, want %v", c.filters, got, c.want)
		}
	}
	for _, bad := range []map[string]any{{"state": "running"}, {"state": 3}, {"name": 4}, {"owner": "bob"}} {
		_, err := e.b.List(ctx, alice, resID, iri.JobQuery{}, iri.Page{Limit: 10}, bad)
		_ = wantStatus(t, err, http.StatusUnprocessableEntity)
	}
}

func TestTranslationRefusalsPassThrough(t *testing.T) {
	e := newEnv(t)
	s := echoSpec("x")
	s.Resources.NodeCount = ptr(2)
	_, err := e.b.Submit(context.Background(), alice, resID, s, "k")
	ie := wantStatus(t, err, http.StatusNotImplemented)
	if ie.InvalidParams[0].Name != "resources.node_count" {
		t.Errorf("names %v", ie.InvalidParams)
	}
	if e.f.submits != 0 {
		t.Error("a refused spec was submitted")
	}
}

func TestChangedFields(t *testing.T) {
	a := echoSpec("x")
	b := echoSpec("x")
	if got := changedFields(a, b); len(got) != 0 {
		t.Errorf("equal specs differ in %v", got)
	}
	b.Resources.Memory = ptr(1)
	b.Name = ptr("n")
	b.Attributes.Account = nil
	if got := changedFields(a, b); !reflect.DeepEqual(got, []string{"attributes.account", "name", "resources.memory"}) {
		t.Errorf("changed = %v", got)
	}
	b = echoSpec("x")
	b.Container = &api.Container{Image: "x"}
	if got := changedFields(a, b); !reflect.DeepEqual(got, []string{"container.image"}) {
		t.Errorf("changed = %v", got)
	}
}
