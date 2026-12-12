package allocation

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
)

func TestParseOverdraft(t *testing.T) {
	cases := []struct {
		in         string
		hours, pct float64
		bad        bool
	}{
		{"", 0, 0, false},
		{"50", 50, 0, false},
		{"12.5%", 0, 12.5, false},
		{" 10 % ", 0, 10, false},
		{"-1", 0, 0, true},
		{"ten", 0, 0, true},
		{"NaN", 0, 0, true},
	}
	for _, c := range cases {
		h, p, err := ParseOverdraft(c.in)
		if (err != nil) != c.bad || h != c.hours || p != c.pct {
			t.Errorf("ParseOverdraft(%q) = %v, %v, %v", c.in, h, p, err)
		}
	}
	if len(cases) != 7 {
		t.Fatal("case count")
	}
}

func TestDecide(t *testing.T) {
	a := Allocation{ID: "a1", Project: "ProjA", Amount: 100}
	cases := []struct {
		name               string
		p                  Policy
		used               float64
		req                Request
		allow, warn, check bool
	}{
		{"none ignores everything", Policy{Mode: ModeNone}, 500, Request{}, true, false, false},
		{"warn, balance left, no duration", Policy{Mode: ModeWarn}, 99, Request{}, true, false, true},
		{"warn, exhausted, no duration", Policy{Mode: ModeWarn}, 100, Request{}, true, true, true},
		{"deny, exhausted, no duration", Policy{Mode: ModeDeny}, 100, Request{}, false, false, true},
		{"deny, balance left, no duration", Policy{Mode: ModeDeny}, 99.5, Request{}, true, false, true},
		// 10 h on 1 node = 10 node-hours; 9 left.
		{"deny, duration over the balance", Policy{Mode: ModeDeny}, 91, Request{Seconds: 36000}, false, false, true},
		{"deny, duration within the balance", Policy{Mode: ModeDeny}, 90, Request{Seconds: 36000}, true, false, true},
		{"warn, duration over the balance", Policy{Mode: ModeWarn}, 91, Request{Seconds: 36000}, true, true, true},
		// 2 h x 8 cores / 4 per node = 4 node-hours; 3 left.
		{"deny, cores per node", Policy{Mode: ModeDeny, Rule: Rule{CoresPerNode: 4}}, 97, Request{Seconds: 7200, Cpus: 8}, false, false, true},
		{"deny, cores per node fits", Policy{Mode: ModeDeny, Rule: Rule{CoresPerNode: 4}}, 96, Request{Seconds: 7200, Cpus: 8}, true, false, true},
		// Overdraft: 100 + 20 = 120.
		{"absolute overdraft", Policy{Mode: ModeDeny, Overdraft: 20}, 119, Request{}, true, false, true},
		{"absolute overdraft used up", Policy{Mode: ModeDeny, Overdraft: 20}, 120, Request{}, false, false, true},
		{"percent overdraft", Policy{Mode: ModeDeny, OverdraftPercent: 10}, 109, Request{}, true, false, true},
		{"percent overdraft used up", Policy{Mode: ModeDeny, OverdraftPercent: 10}, 110.5, Request{}, false, false, true},
	}
	for _, c := range cases {
		d := c.p.Decide(a, c.used, 0, 0, c.req)
		if d.Allow != c.allow || d.Warn != c.warn || d.Checked != c.check {
			t.Errorf("%s: %+v; want allow=%v warn=%v checked=%v", c.name, d, c.allow, c.warn, c.check)
		}
		if (!d.Allow || d.Warn) && !strings.Contains(d.Message, "ProjA") {
			t.Errorf("%s: message %q does not name the project", c.name, d.Message)
		}
	}
	if len(cases) != 14 {
		t.Fatal("case count")
	}
}

func TestStoreLifecycle(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	s := e.store
	until := t0.Add(30 * 24 * time.Hour)
	a, err := s.Create(ctx, Allocation{Project: "ProjA", Amount: 100, ValidFrom: t0.Add(-time.Hour), ValidUntil: &until}, "root", "FY27")
	if err != nil {
		t.Fatal(err)
	}
	// Overlapping windows of one project are refused, whatever the case.
	if _, err := s.Create(ctx, Allocation{Project: "proja", Amount: 5}, "root", ""); err == nil || !strings.Contains(err.Error(), "may not overlap") {
		t.Errorf("overlapping create: %v", err)
	}
	// One that starts when it ends is not.
	b, err := s.Create(ctx, Allocation{Project: "ProjA", Amount: 50, ValidFrom: until}, "root", "FY28")
	if err != nil {
		t.Fatal(err)
	}
	amt := 150.0
	if a, err = s.Set(ctx, a.ID, Update{Amount: &amt}, "root", "more"); err != nil || a.Amount != 150 {
		t.Fatalf("set: %+v %v", a, err)
	}
	later := until.Add(time.Hour)
	if _, err := s.Set(ctx, a.ID, Update{ValidUntil: &later}, "root", ""); err == nil {
		t.Error("extending into the next allocation's window was allowed")
	}
	if got, ok, err := s.Active(ctx, "PROJA", e.clock.Now()); err != nil || !ok || got.ID != a.ID {
		t.Errorf("active: %+v %v %v", got, ok, err)
	}

	// Usage: a debit and a credit.
	if _, err := s.Adjust(ctx, "ProjA", 10, "root", "manual charge"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Adjust(ctx, "ProjA", -4, "root", "refund for a failed node"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Adjust(ctx, "ProjA", 3, "root", " "); err == nil {
		t.Error("an adjustment without a reason was allowed")
	}
	u, err := s.AllocationUsage(ctx, a, "")
	if err != nil || !near(u.NodeHours, 6) || !near(u.Adjustments, 6) || u.Jobs != 0 {
		t.Errorf("usage %+v %v; want 6 from adjustments", u, err)
	}
	// A user's usage leaves adjustments out.
	if u, _ := s.AllocationUsage(ctx, a, "alice"); u.NodeHours != 0 {
		t.Errorf("alice's usage %+v; want 0", u)
	}

	e.clock.Add(time.Hour)
	if a, err = s.Expire(ctx, a.ID, e.clock.Now(), "root", "ended early"); err != nil || !a.ValidUntil.Equal(e.clock.Now()) {
		t.Fatalf("expire: %+v %v", a, err)
	}
	if _, ok, _ := s.Active(ctx, "ProjA", e.clock.Now()); ok {
		t.Error("active after expiry")
	}
	e.clock.Add(time.Second)
	if _, err := s.Delete(ctx, b.ID, "root", "mistake"); err != nil {
		t.Fatal(err)
	}
	if list, _ := s.List(ctx, "ProjA", false); len(list) != 1 {
		t.Errorf("list without deleted: %d; want 1", len(list))
	}
	if list, _ := s.List(ctx, "ProjA", true); len(list) != 2 {
		t.Errorf("list with deleted: %d; want 2", len(list))
	}
	if _, err := s.Set(ctx, b.ID, Update{Amount: &amt}, "root", ""); err == nil {
		t.Error("changing a deleted allocation was allowed")
	}

	changes, err := s.Changes(ctx, "ProjA", "")
	if err != nil {
		t.Fatal(err)
	}
	var actions []string
	for _, c := range changes {
		actions = append(actions, c.Action)
	}
	want := "create create set adjust adjust expire delete"
	if strings.Join(actions, " ") != want {
		t.Errorf("change actions %q; want %q", strings.Join(actions, " "), want)
	}
	if c := changes[2]; c.Actor != "root" || c.Reason != "more" || *c.OldAmount != 100 || *c.Amount != 150 || !strings.Contains(c.Detail, "100 -> 150") {
		t.Errorf("set change record %+v", c)
	}
}

func TestImportAndDefault(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	s := e.store
	created, err := s.Import(ctx, map[string]float64{"ProjA": 500, "ProjB": 20}, "htcondor-iri", "IRI_ACCOUNT_ALLOCATIONS")
	if err != nil || strings.Join(created, ",") != "ProjA,ProjB" {
		t.Fatalf("import: %v %v", created, err)
	}
	a, err := s.Get(ctx, DerivedID("fac", "ProjA"))
	if err != nil || a.Amount != 500 {
		t.Fatalf("imported allocation: %+v %v", a, err)
	}
	// An administrator's change survives a restart that imports again.
	amt := 900.0
	if _, err := s.Set(ctx, a.ID, Update{Amount: &amt}, "root", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Delete(ctx, DerivedID("fac", "ProjB"), "root", ""); err != nil {
		t.Fatal(err)
	}
	created, err = s.Import(ctx, map[string]float64{"ProjA": 500, "ProjB": 20}, "htcondor-iri", "IRI_ACCOUNT_ALLOCATIONS")
	if err != nil || len(created) != 0 {
		t.Errorf("second import created %v (%v)", created, err)
	}
	if a, _ := s.Get(ctx, a.ID); a.Amount != 900 {
		t.Errorf("amount after reimport %v; want 900", a.Amount)
	}

	// A default allocation, made once, concurrently.
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, ok, err := s.ActiveOrDefault(ctx, "ProjC", 1000, "htcondor-iri"); err != nil || !ok {
				t.Errorf("default: %v %v", ok, err)
			}
		}()
	}
	wg.Wait()
	list, _ := s.List(ctx, "ProjC", true)
	changes, _ := s.Changes(ctx, "ProjC", "")
	if len(list) != 1 || list[0].Amount != 1000 || len(changes) != 1 {
		t.Errorf("default allocations %+v, changes %d; want one of 1000 with one change record", list, len(changes))
	}
	// A configured allocation read before the import gets its own amount.
	s.Seed = map[string]float64{"ProjD": 7}
	if a, ok, err := s.ActiveOrDefault(ctx, "ProjD", 1000, "htcondor-iri"); err != nil || !ok || a.Amount != 7 {
		t.Errorf("seeded project: %+v %v %v; want 7", a, ok, err)
	}
	if created, err := s.Import(ctx, s.Seed, "htcondor-iri", "IRI_ACCOUNT_ALLOCATIONS"); err != nil || len(created) != 0 {
		t.Errorf("import after the read created %v (%v)", created, err)
	}
	// A deleted default is not made again; ProjB keeps no allocation.
	if _, ok, err := s.ActiveOrDefault(ctx, "ProjB", 1000, "htcondor-iri"); err != nil || ok {
		t.Errorf("ProjB after its deletion: %v %v; want none", ok, err)
	}
}

func TestDecideReservations(t *testing.T) {
	a := Allocation{ID: "a1", Project: "ProjA", Amount: 100}
	p := Policy{Mode: ModeDeny}
	cases := []struct {
		name                   string
		used, reserved, credit float64
		req                    Request
		allow                  bool
		remaining              float64
	}{
		// 100 - 60 - 30 = 10 available.
		{"fits after reservations", 60, 30, 0, Request{Seconds: 36000}, true, 10},
		{"over after reservations", 60, 30, 0, Request{Seconds: 39600}, false, 10},
		// Reservations alone use it up: a job without a duration is refused.
		{"reserved to the limit", 40, 60, 0, Request{}, false, 0},
		{"one node-hour left", 40, 59, 0, Request{}, true, 1},
		// An update's own reservation (20) is given back first.
		{"credit makes it fit", 60, 30, 20, Request{Seconds: 108000}, true, 30},
		{"credit is not enough", 60, 30, 20, Request{Seconds: 111600}, false, 30},
	}
	for _, c := range cases {
		d := p.Decide(a, c.used, c.reserved, c.credit, c.req)
		if d.Allow != c.allow || d.Remaining != c.remaining {
			t.Errorf("%s: %+v; want allow=%v remaining=%v", c.name, d, c.allow, c.remaining)
		}
	}
	if len(cases) != 6 {
		t.Fatal("case count")
	}
}

func TestChecker(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	if _, err := e.store.Create(ctx, Allocation{Project: "ProjA", Amount: 10, ValidFrom: t0.Add(-time.Hour)}, "root", ""); err != nil {
		t.Fatal(err)
	}
	e.finish(hist(t, 1, "alice", "ProjA", 9*3600, 1, t0.Add(-time.Minute)))
	r := e.reconciler(ReconcilerOptions{})
	e.pass(r)
	c := &Checker{Store: e.store, Policy: Policy{Mode: ModeDeny}}
	cases := []struct {
		req          Request
		allow, noAll bool
	}{
		{Request{Project: "ProjA", Seconds: 3600}, true, false},
		{Request{Project: "ProjA", Seconds: 7200}, false, false},
		{Request{Project: "ProjA"}, true, false},
		// No allocation in force: refused under deny.
		{Request{Project: "NoAllocation", Seconds: 60}, false, true},
		{Request{Project: "NoAllocation"}, false, true},
		// No project: not checked.
		{Request{}, true, false},
	}
	for _, cs := range cases {
		d, err := c.Check(ctx, cs.req)
		if err != nil || d.Allow != cs.allow || d.NoAllocation != cs.noAll {
			t.Errorf("deny %+v: %+v %v; want allow=%v no_allocation=%v", cs.req, d, err, cs.allow, cs.noAll)
		}
	}
	if d, _ := c.Check(ctx, Request{Project: "NoAllocation"}); !strings.Contains(d.Message, "NoAllocation has no allocation") {
		t.Errorf("no-allocation message %q", d.Message)
	}
	// Under warn it is accepted with a warning; under none, silently.
	c.Policy.Mode = ModeWarn
	if d, _ := c.Check(ctx, Request{Project: "NoAllocation"}); !d.Allow || !d.Warn || !d.NoAllocation {
		t.Errorf("warn, no allocation: %+v", d)
	}
	c.Policy.Mode = ModeNone
	if d, _ := c.Check(ctx, Request{Project: "NoAllocation"}); !d.Allow || d.Warn || d.Checked {
		t.Errorf("none, no allocation: %+v", d)
	}
	c.Policy.Mode = ModeDeny

	// A queued job reserving 0.5 node-hours leaves 0.5.
	e.mirror.add(TableJobs, idleJob(t, 2, "bob", "ProjA", 1800, 1, t0))
	e.pass(r)
	if d, _ := c.Check(ctx, Request{Project: "ProjA", Seconds: 3600}); d.Allow || d.Reserved != 0.5 || d.Remaining != 0.5 {
		t.Errorf("1 h with 0.5 reserved: %+v; want refused, 0.5 remaining", d)
	}
	if d, _ := c.Check(ctx, Request{Project: "ProjA", Seconds: 1800}); !d.Allow {
		t.Errorf("30 min with 0.5 remaining: %+v", d)
	}

	// Updates: job 2's own reservation is given back before the check.
	key := "job:ap#2.0#1"
	old := Request{Project: "ProjA", Seconds: 1800, Cpus: 1}
	for _, cs := range []struct {
		req   Request
		allow bool
	}{
		{Request{Project: "ProjA", Seconds: 3600, Cpus: 1}, true},  // 1 = 0.5 + its 0.5
		{Request{Project: "ProjA", Seconds: 3601, Cpus: 1}, false}, // just over
		{Request{Project: "ProjA", Seconds: 1800, Cpus: 3}, false}, // 1.5 node-hours of cores? one node each: 0.5, same
		{Request{Project: "ProjA", Seconds: 600, Cpus: 1}, true},   // a decrease
		{Request{Project: "ProjA", Cpus: 1}, true},                 // dropping the limit: something (1) is left
	} {
		d, err := c.CheckUpdate(ctx, old, cs.req, key)
		want := cs.allow
		if cs.req.Cpus == 3 {
			// With one node per job, more cores ask for no more node-hours.
			want = true
		}
		if err != nil || d.Allow != want {
			t.Errorf("update to %+v: %+v %v; want allow=%v", cs.req, d, err, want)
		}
	}
	// With cores per node, more cores are an increase.
	c.Policy.Rule.CoresPerNode = 1
	if d, _ := c.CheckUpdate(ctx, old, Request{Project: "ProjA", Seconds: 1800, Cpus: 3}, key); d.Allow {
		t.Errorf("3 cores for 30 min with 1 left: %+v; want refused", d)
	}
	c.Policy.Rule.CoresPerNode = 0

	if _, err := e.store.Adjust(ctx, "ProjA", 1, "root", "use it up"); err != nil {
		t.Fatal(err)
	}
	if d, _ := c.Check(ctx, Request{Project: "ProjA"}); d.Allow || d.Remaining >= 0 {
		t.Errorf("exhausted: %+v", d)
	}
}

// recordingHolder records holds and releases.
type recordingHolder struct {
	mu    sync.Mutex
	calls []string
	m     *fakeMirror
	t     *testing.T
}

// checkConstraint fails the test if cons would select a job not submitted
// through the API: each queued job, with IriJob removed, must not match.
func (h *recordingHolder) checkConstraint(cons string) {
	if h.t == nil {
		return
	}
	expr, err := classad.ParseExpr(cons)
	if err != nil {
		h.t.Errorf("constraint %q: %v", cons, err)
		return
	}
	h.m.mu.Lock()
	defer h.m.mu.Unlock()
	for _, ad := range h.m.tables[TableJobs] {
		plain, err := classad.ParseOld(ad.MarshalOld())
		if err != nil {
			h.t.Fatal(err)
		}
		plain.Delete("IriJob")
		if b, err := expr.Eval(plain).BoolValue(); err == nil && b {
			h.t.Errorf("constraint %q selects a job not submitted through the API: %s", cons, plain.MarshalOld())
		}
	}
}

func (h *recordingHolder) Hold(_ context.Context, owner, cons, reason string) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, "hold "+owner)
	h.checkConstraint(cons)
	ads, err := h.m.match(TableJobs, cons)
	for _, ad := range ads {
		ad.InsertAttr("JobStatus", 5)
		ad.InsertAttrString("HoldReason", reason+" (by user "+owner+")")
	}
	return len(ads), err
}

func (h *recordingHolder) Release(_ context.Context, owner, cons, _ string) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, "release "+owner)
	h.checkConstraint(cons)
	ads, err := h.m.match(TableJobs, cons)
	for _, ad := range ads {
		ad.InsertAttr("JobStatus", 1)
		ad.Delete("HoldReason")
	}
	return len(ads), err
}

func TestHoldEnforcer(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	if _, err := e.store.Create(ctx, Allocation{Project: "ProjA", Amount: 2, ValidFrom: t0.Add(-time.Hour)}, "root", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.Create(ctx, Allocation{Project: "ProjB", Amount: 100, ValidFrom: t0.Add(-time.Hour)}, "root", ""); err != nil {
		t.Fatal(err)
	}
	e.finish(hist(t, 1, "alice", "ProjA", 2*3600, 1, t0.Add(-time.Minute)))
	idle := func(id int, owner, project string) {
		e.mirror.add(TableJobs, mustAd(t, fmt.Sprintf(`[GlobalJobId = "ap#%d.0#1"; ClusterId = %d; ProcId = 0; Owner = %q; ProjectName = %q; JobStatus = 1; RemoteWallClockTime = 0; IriJob = true]`, id, id, owner, project)))
	}
	idle(10, "alice", "ProjA")
	idle(11, "bob", "ProjA")
	idle(12, "bob", "ProjA")
	idle(13, "alice", "ProjB")
	e.mirror.add(TableJobs, running(t, 14, "carol", "ProjA", 0, 1, t0))
	// dave's condor_submit job of ProjA: never held.
	e.mirror.add(TableJobs, plainIdleJob(t, 15, "dave", "ProjA", 0, 1, t0))
	h := &recordingHolder{m: e.mirror, t: t}
	enf := &HoldEnforcer{Store: e.store, Mirror: e.mirror, Holder: h, Policy: Policy{Mode: ModeDeny}, Now: e.clock.Now}
	r := e.reconciler(ReconcilerOptions{Enforcer: enf})
	e.pass(r)
	if got := strings.Join(h.calls, ","); got != "hold alice,hold bob" {
		t.Errorf("calls %q; want holds for alice and bob", got)
	}
	held, _ := e.mirror.match(TableJobs, "JobStatus == 5")
	if len(held) != 3 {
		t.Errorf("%d jobs held; want ProjA's 3 idle jobs (not ProjB's, not the running one)", len(held))
	}
	// Nothing new to do while still exhausted.
	h.calls = nil
	e.pass(r)
	if len(h.calls) != 0 {
		t.Errorf("second pass calls %v; want none", h.calls)
	}
	// A credit gives ProjA node-hours again: its jobs are released.
	if _, err := e.store.Adjust(ctx, "ProjA", -5, "root", "credit"); err != nil {
		t.Fatal(err)
	}
	e.pass(r)
	if got := strings.Join(h.calls, ","); got != "release alice,release bob" {
		t.Errorf("calls %q; want releases for alice and bob", got)
	}
	if held, _ := e.mirror.match(TableJobs, "JobStatus == 5"); len(held) != 0 {
		t.Errorf("%d jobs still held", len(held))
	}
	if ads, _ := e.mirror.match(TableJobs, "ClusterId == 15 && JobStatus == 1"); len(ads) != 1 {
		t.Error("dave's condor_submit job is not idle")
	}
}

// With reservations, the enforcer admits idle and held jobs oldest first
// while they fit, holds the rest, and settles: a second pass changes
// nothing.
func TestHoldEnforcerReservations(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	if _, err := e.store.Create(ctx, Allocation{Project: "ProjA", Amount: 10, ValidFrom: t0.Add(-time.Hour)}, "root", ""); err != nil {
		t.Fatal(err)
	}
	e.finish(hist(t, 1, "alice", "ProjA", 2*3600, 1, t0.Add(-time.Minute))) // 2 used: 8 available
	e.mirror.add(TableJobs,
		idleJob(t, 10, "alice", "ProjA", 3*3600, 1, t0.Add(-4*time.Hour)), // 3: fits (5 left)
		idleJob(t, 11, "bob", "ProjA", 6*3600, 1, t0.Add(-3*time.Hour)),   // 6: does not fit
		idleJob(t, 12, "bob", "ProjA", 4*3600, 1, t0.Add(-2*time.Hour)),   // 4: fits (1 left)
		idleJob(t, 13, "alice", "ProjA", 0, 1, t0.Add(-time.Hour)),        // no duration, 1 left: fits
		// Held by bob himself: reserves 1 (taken first), so job 13 no longer fits.
		mustAd(t, `[GlobalJobId = "ap#14.0#1"; ClusterId = 14; ProcId = 0; Owner = "bob"; ProjectName = "ProjA"; JobStatus = 5; HoldReason = "mine"; AllowedExecuteDuration = 3600; RequestCpus = 1; QDate = 1; IriJob = true]`),
		// condor_submit jobs, idle and held by their user, with durations:
		// they reserve nothing and are never held.
		plainIdleJob(t, 15, "carol", "ProjA", 36000, 1, t0.Add(-5*time.Hour)),
		mustAd(t, `[GlobalJobId = "ap#16.0#1"; ClusterId = 16; ProcId = 0; Owner = "carol"; ProjectName = "ProjA"; JobStatus = 5; HoldReason = "mine"; AllowedExecuteDuration = 36000; RequestCpus = 1; QDate = 1]`),
	)
	h := &recordingHolder{m: e.mirror, t: t}
	enf := &HoldEnforcer{Store: e.store, Mirror: e.mirror, Holder: h, Policy: Policy{Mode: ModeDeny}, Now: e.clock.Now}
	r := e.reconciler(ReconcilerOptions{Enforcer: enf})
	e.pass(r)
	held := func() string {
		ads, _ := e.mirror.match(TableJobs, `JobStatus == 5 && substr(HoldReason, 0, 14) == "htcondor-iri: "`)
		var ids []string
		for _, ad := range ads {
			c, _ := ad.EvaluateAttrInt("ClusterId")
			ids = append(ids, fmt.Sprint(c))
		}
		slices.Sort(ids)
		return strings.Join(ids, ",")
	}
	if got := held(); got != "11,13" {
		t.Errorf("held %q; want 11 (6 > 4 available) and 13 (nothing left after 12)", got)
	}
	for i := range 2 {
		h.calls = nil
		e.pass(r)
		if len(h.calls) != 0 || held() != "11,13" {
			t.Errorf("pass %d: calls %v, held %q; want no change", i+2, h.calls, held())
		}
	}
	// A credit of 5: 12 available. Oldest first, 10 (3) and 11 (6) fit,
	// leaving 3: 12 (4) is held in turn, 13 (no duration) runs.
	if _, err := e.store.Adjust(ctx, "ProjA", -5, "root", "credit"); err != nil {
		t.Fatal(err)
	}
	e.pass(r)
	if got := held(); got != "12" {
		t.Errorf("after a credit of 5: held %q; want 12", got)
	}
}

// A mirror that answered non-API jobs despite the constraint: the
// enforcer checks every ad itself and never acts on them.
func TestHoldEnforcerChecksEveryAd(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	if _, err := e.store.Create(ctx, Allocation{Project: "ProjA", Amount: 1, ValidFrom: t0.Add(-time.Hour)}, "root", ""); err != nil {
		t.Fatal(err)
	}
	e.finish(hist(t, 1, "alice", "ProjA", 2*3600, 1, t0.Add(-time.Minute))) // exhausted
	e.mirror.add(TableJobs,
		idleJob(t, 10, "alice", "ProjA", 0, 1, t0),
		plainIdleJob(t, 11, "dave", "ProjA", 0, 1, t0),
		mustAd(t, `[GlobalJobId = "ap#12.0#1"; ClusterId = 12; ProcId = 0; Owner = "erin"; ProjectName = "ProjA"; JobStatus = 1; IriJob = true; IriTask = true; QDate = 1]`),
		// A condor_submit job someone held with a reason like the enforcer's.
		mustAd(t, `[GlobalJobId = "ap#13.0#1"; ClusterId = 13; ProcId = 0; Owner = "frank"; ProjectName = "ProjB"; JobStatus = 5; HoldReason = "`+HoldReason("ProjB")+`"; QDate = 1]`),
	)
	e.mirror.loose = true
	h := &recordingHolder{m: e.mirror, t: t}
	enf := &HoldEnforcer{Store: e.store, Mirror: e.mirror, Holder: h, Policy: Policy{Mode: ModeDeny}, Now: e.clock.Now}
	e.pass(e.reconciler(ReconcilerOptions{Enforcer: enf}))
	if got := strings.Join(h.calls, ","); got != "hold alice" {
		t.Errorf("calls %q; want only alice's API job held", got)
	}
}

// The query that selects the jobs to hold or release asks htcondordb for
// API jobs only.
func TestHoldEnforcerQueryConstraint(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	if _, err := e.store.Create(ctx, Allocation{Project: "ProjA", Amount: 1, ValidFrom: t0.Add(-time.Hour)}, "root", ""); err != nil {
		t.Fatal(err)
	}
	enf := &HoldEnforcer{Store: e.store, Mirror: e.mirror, Holder: &recordingHolder{m: e.mirror, t: t}, Policy: Policy{Mode: ModeDeny}, Now: e.clock.Now}
	if err := enf.Enforce(ctx); err != nil {
		t.Fatal(err)
	}
	if len(e.mirror.jobsConstraints) != 1 {
		t.Fatalf("%d jobs queries; want 1", len(e.mirror.jobsConstraints))
	}
	expr, err := classad.ParseExpr(e.mirror.jobsConstraints[0])
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		ad   *classad.ClassAd
		want bool
	}{
		{idleJob(t, 1, "alice", "ProjA", 3600, 1, t0), true},
		{plainIdleJob(t, 2, "alice", "ProjA", 3600, 1, t0), false},
		{mustAd(t, `[Owner = "alice"; ProjectName = "ProjA"; JobStatus = 5; IriJob = false]`), false},
		{mustAd(t, `[Owner = "alice"; ProjectName = "ProjA"; JobStatus = 1; IriJob = true; IriTask = true]`), false},
		{mustAd(t, `[Owner = "alice"; ProjectName = "ProjA"; JobStatus = 5; IriJob = true]`), true},
	}
	for i, c := range cases {
		got, _ := expr.Eval(c.ad).BoolValue()
		if got != c.want {
			t.Errorf("case %d: constraint %q gives %v; want %v", i, e.mirror.jobsConstraints[0], got, c.want)
		}
	}
}
