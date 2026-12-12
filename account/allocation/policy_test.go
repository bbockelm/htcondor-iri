package allocation

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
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
		d := c.p.Decide(a, c.used, c.req)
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

func TestChecker(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	if _, err := e.store.Create(ctx, Allocation{Project: "ProjA", Amount: 10, ValidFrom: t0.Add(-time.Hour)}, "root", ""); err != nil {
		t.Fatal(err)
	}
	e.mirror.add(TableHistory, hist(t, 1, "alice", "ProjA", 9*3600, 1, t0.Add(-time.Minute)))
	e.pass(e.reconciler(ReconcilerOptions{}))
	c := &Checker{Store: e.store, Policy: Policy{Mode: ModeDeny}}
	cases := []struct {
		req   Request
		allow bool
	}{
		{Request{Project: "ProjA", Seconds: 3600}, true},
		{Request{Project: "ProjA", Seconds: 7200}, false},
		{Request{Project: "ProjA"}, true},
		{Request{Project: "NoAllocation", Seconds: 1 << 30}, true},
		{Request{}, true},
	}
	for _, cs := range cases {
		d, err := c.Check(ctx, cs.req)
		if err != nil || d.Allow != cs.allow {
			t.Errorf("%+v: %+v %v; want allow=%v", cs.req, d, err, cs.allow)
		}
	}
	if _, err := e.store.Adjust(ctx, "ProjA", 1, "root", "use it up"); err != nil {
		t.Fatal(err)
	}
	if d, _ := c.Check(ctx, Request{Project: "ProjA"}); d.Allow || d.Remaining != 0 {
		t.Errorf("exhausted: %+v", d)
	}
}

// recordingHolder records holds and releases.
type recordingHolder struct {
	mu    sync.Mutex
	calls []string
	m     *fakeMirror
}

func (h *recordingHolder) Hold(_ context.Context, owner, cons, reason string) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, "hold "+owner)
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
	e.mirror.add(TableHistory, hist(t, 1, "alice", "ProjA", 2*3600, 1, t0.Add(-time.Minute)))
	idle := func(id int, owner, project string) {
		e.mirror.add(TableJobs, mustAd(t, fmt.Sprintf(`[GlobalJobId = "ap#%d.0#1"; ClusterId = %d; Owner = %q; ProjectName = %q; JobStatus = 1; RemoteWallClockTime = 0]`, id, id, owner, project)))
	}
	idle(10, "alice", "ProjA")
	idle(11, "bob", "ProjA")
	idle(12, "bob", "ProjA")
	idle(13, "alice", "ProjB")
	e.mirror.add(TableJobs, running(t, 14, "carol", "ProjA", 0, 1, t0))
	h := &recordingHolder{m: e.mirror}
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
}
