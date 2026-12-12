package htcondor

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"

	"github.com/bbockelm/htcondor-iri/account/allocation"
	"github.com/bbockelm/htcondor-iri/account/allocation/allocationtest"
	"github.com/bbockelm/htcondor-iri/iri"
	"github.com/bbockelm/htcondor-iri/principal"
	"github.com/bbockelm/htcondor-iri/store"
)

// fakeMirror evaluates each query's constraint against in-memory ads, so
// the constraints the Source builds are exercised, not just passed along.
type fakeMirror struct {
	mu     sync.Mutex
	tables map[string][]*classad.ClassAd
	fail   error
	calls  int
	limits []int
}

func ad(t *testing.T, text string) *classad.ClassAd {
	t.Helper()
	a, err := classad.Parse(text)
	if err != nil {
		t.Fatalf("parse %s: %v", text, err)
	}
	return a
}

func (m *fakeMirror) Query(_ context.Context, table, constraint string, _ []string, limit int) ([]*classad.ClassAd, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls++
	m.limits = append(m.limits, limit)
	if m.fail != nil {
		return nil, m.fail
	}
	expr, err := classad.ParseExpr(constraint)
	if err != nil {
		return nil, err
	}
	var out []*classad.ClassAd
	for _, a := range m.tables[table] {
		if b, err := expr.Eval(a).BoolValue(); err == nil && b {
			out = append(out, a)
			if limit > 0 && len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}

// Ascending implements allocation.Mirror.
func (m *fakeMirror) Ascending(ctx context.Context, table, constraint string, attrs []string, orderAttr string, limit int) ([]*classad.ClassAd, error) {
	all, err := m.Query(ctx, table, constraint, attrs, 0)
	if err != nil {
		return nil, err
	}
	sorted := slices.Clone(all)
	slices.SortStableFunc(sorted, func(a, b *classad.ClassAd) int {
		x, _ := a.EvaluateAttrInt(orderAttr)
		y, _ := b.EvaluateAttrInt(orderAttr)
		return int(x - y)
	})
	if limit > 0 && len(sorted) > limit {
		sorted = sorted[:limit]
	}
	return sorted, nil
}

func fixture(t *testing.T) *fakeMirror {
	return &fakeMirror{tables: map[string][]*classad.ClassAd{
		TableJobs: {
			ad(t, `[Owner = "alice"; ProjectName = "Queued"; QDate = 1797000000]`),
			ad(t, `[Owner = "alice"; QDate = 1797000000]`),                                           // no project
			ad(t, `[Owner = "alice"; ProjectName = "TaskOnly"; IriTask = true; QDate = 1797000000]`), // a task job
			ad(t, `[Owner = "bob"; ProjectName = "BobOnly"; QDate = 1797000000]`),
		},
		TableHistory: {
			// alice in Shared: 2 h on 4 cpus, and 1 h on 1 cpu.
			ad(t, `[GlobalJobId = "ap#1.0#1"; Owner = "alice"; ProjectName = "Shared"; RemoteWallClockTime = 7200; RequestCpus = 4; CompletionDate = 1797001000; EnteredHistoryTime = 1797001000]`),
			ad(t, `[GlobalJobId = "ap#2.0#1"; Owner = "alice"; ProjectName = "Shared"; RemoteWallClockTime = 3600.0; CompletionDate = 1797002000; EnteredHistoryTime = 1797002000]`),
			// bob in Shared: 3 h on 2 cpus.
			ad(t, `[GlobalJobId = "ap#3.0#1"; Owner = "bob"; ProjectName = "Shared"; RemoteWallClockTime = 10800; RequestCpus = 2; EnteredHistoryTime = 1797000500]`),
			// A task job never counts.
			ad(t, `[GlobalJobId = "ap#4.0#1"; Owner = "alice"; ProjectName = "Shared"; IriTask = true; RemoteWallClockTime = 360000; RequestCpus = 1; EnteredHistoryTime = 1797000500]`),
			// RequestCpus that is not a usable number counts as 1.
			ad(t, `[GlobalJobId = "ap#5.0#1"; Owner = "alice"; ProjectName = "Odd"; RemoteWallClockTime = 1800; RequestCpus = "many"; EnteredHistoryTime = 1797000500]`),
			ad(t, `[GlobalJobId = "ap#6.0#1"; Owner = "bob"; ProjectName = "BobOnly"; RemoteWallClockTime = 3600; RequestCpus = 1; EnteredHistoryTime = 1797000500]`),
		},
	}}
}

var alice = principal.Principal{LocalUser: "alice", Project: "amsc-alice"}

// staticMap is a ProjectMap.
type staticMap struct {
	m   map[string][]string
	err error
}

func (s staticMap) Projects(user string) ([]string, error) { return s.m[user], s.err }

// projectMap is the administrator's map the tests use unless they set
// their own: alice belongs to the projects her history shows, and to one
// she has no jobs in; bob to his own.
var projectMap = staticMap{m: map[string][]string{
	"alice": {"Shared", "Queued", "Odd", "NoJobs"},
	"bob":   {"Shared", "BobOnly"},
}}

// newSource returns a Source over m, with allocation tables in memory
// into which a reconciler pass has charged m's history.
func newSource(t *testing.T, m *fakeMirror, o Options) *Source {
	t.Helper()
	o.Mirror = m
	if o.ProjectMap == nil {
		o.ProjectMap = projectMap
	}
	o.IDNamespace = "fac"
	if o.Allocations == nil {
		o.Allocations = allocation.NewStore(store.NewMemory(), "fac")
	}
	s, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	reconcile(t, s, m)
	return s
}

func reconcile(t *testing.T, s *Source, m *fakeMirror) {
	t.Helper()
	log := allocationtest.SliceLog{Ads: func() []*classad.ClassAd { return m.tables[TableHistory] }}
	r, err := allocation.NewReconciler(allocation.ReconcilerOptions{Store: s.o.Allocations, Mirror: m, Log: log, Rule: s.o.Policy.Rule})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func allocate(t *testing.T, s *Source, amounts map[string]float64) {
	t.Helper()
	if _, err := s.o.Allocations.Import(context.Background(), amounts, "test", "test"); err != nil {
		t.Fatal(err)
	}
}

func isStatus(err error, code int) bool {
	var e *iri.Error
	return errors.As(err, &e) && e.Status == code
}

func TestProjects(t *testing.T) {
	s := newSource(t, fixture(t), Options{})
	ps, err := s.Projects(context.Background(), alice)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, p := range ps {
		ids = append(ids, p.Id)
		if p.Name != p.Id || len(p.UserIds) != 1 || p.UserIds[0] != "alice" || p.LastModified.IsZero() {
			t.Errorf("project %+v", p)
		}
	}
	// Sorted; the map's and the token's project. Not bob's project, not
	// a task job's.
	if got := strings.Join(ids, ","); got != "NoJobs,Odd,Queued,Shared,amsc-alice" {
		t.Errorf("projects = %s", got)
	}
	for _, p := range ps {
		if p.Id == "Shared" && p.LastModified.Unix() != 1797002000 {
			t.Errorf("Shared last_modified = %v, want the latest job time", p.LastModified)
		}
	}

	none, err := s.Projects(context.Background(), principal.Principal{LocalUser: "carol"})
	if err != nil || len(none) != 0 {
		t.Errorf("a user with no jobs: %v %v", none, err)
	}
}

func TestCapabilities(t *testing.T) {
	s := newSource(t, fixture(t), Options{ComputeDescription: "the pool"})
	caps, err := s.Capabilities(context.Background())
	if err != nil || len(caps) != 1 {
		t.Fatalf("capabilities %v %v", caps, err)
	}
	if caps[0].Units[0] != UnitNodeHours || !strings.Contains(*caps[0].Description, "the pool") {
		t.Errorf("capability %+v", caps[0])
	}
	// Ids are stable across instances.
	s2 := newSource(t, fixture(t), Options{})
	if c2, _ := s2.Capabilities(context.Background()); c2[0].Id != caps[0].Id {
		t.Errorf("capability id not stable")
	}
}

func TestAllocationsAndUsage(t *testing.T) {
	ctx := context.Background()
	m := fixture(t)
	s := newSource(t, m, Options{})
	allocate(t, s, map[string]float64{"Shared": 500})

	// No default allocation: a project without an entry has none.
	if pas, err := s.ProjectAllocations(ctx, alice, "Queued"); err != nil || len(pas) != 0 {
		t.Errorf("Queued allocations %v %v", pas, err)
	}

	pas, err := s.ProjectAllocations(ctx, alice, "Shared")
	if err != nil || len(pas) != 1 {
		t.Fatalf("Shared allocations %v %v", pas, err)
	}
	pa := pas[0]
	caps, _ := s.Capabilities(ctx)
	if pa.CapabilityID != caps[0].Id {
		t.Errorf("capability id %q", pa.CapabilityID)
	}
	e := pa.Allocation.Entries[0]
	// Every user's jobs, one node each: 2 + 1 + 3 job-hours.
	if e.Allocation != 500 || e.Usage != 6 || e.Unit != UnitNodeHours {
		t.Errorf("project entry %+v", e)
	}
	attrs := *e.Attributes
	if attrs["core_hours"] != 15.0 || attrs["job_hours"] != 6.0 || attrs["jobs"] != 3 || attrs["remaining"] != 494.0 {
		t.Errorf("project entry attributes %v", attrs)
	}

	// An idle job declaring 2 h reserves 2 node-hours.
	m.tables[TableJobs] = append(m.tables[TableJobs], ad(t, `[GlobalJobId = "ap#9.0#1"; ClusterId = 9; ProcId = 0; Owner = "bob"; ProjectName = "Shared"; JobStatus = 1; AllowedExecuteDuration = 7200; RequestCpus = 1; QDate = 1797000000; IriJob = true]`))
	reconcile(t, s, m)
	if pas, err := s.ProjectAllocations(ctx, alice, "Shared"); err != nil {
		t.Fatal(err)
	} else if a := *pas[0].Allocation.Entries[0].Attributes; a["reserved"] != 2.0 || a["reserved_jobs"] != 1 || a["remaining"] != 492.0 || pas[0].Allocation.Entries[0].Usage != 6 {
		t.Errorf("with a reservation: %v", a)
	}

	uas, err := s.UserAllocations(ctx, alice, "Shared", pa.Allocation.Id)
	if err != nil || len(uas) != 1 {
		t.Fatalf("user allocations %v %v", uas, err)
	}
	ue := uas[0].Entries[0]
	// alice alone: 2 + 1 job-hours, 8 + 1 core-hours.
	if uas[0].UserId != "alice" || ue.Allocation != 500 || ue.Usage != 3 || (*ue.Attributes)["core_hours"] != 9.0 {
		t.Errorf("user allocation %+v %v", uas[0], *ue.Attributes)
	}

	if _, err := s.UserAllocations(ctx, alice, "Shared", "not-an-allocation"); !isStatus(err, http.StatusNotFound) {
		t.Errorf("unknown allocation id: %v", err)
	}
	// bob's project is not alice's: not found, never forbidden.
	if _, err := s.ProjectAllocations(ctx, alice, "BobOnly"); !isStatus(err, http.StatusNotFound) {
		t.Errorf("another user's project: %v", err)
	}
	if _, err := s.UserAllocations(ctx, alice, "BobOnly", pa.Allocation.Id); !isStatus(err, http.StatusNotFound) {
		t.Errorf("another user's project, user allocations: %v", err)
	}
}

func TestCoresPerNode(t *testing.T) {
	ctx := context.Background()
	s := newSource(t, fixture(t), Options{DefaultAllocation: 100, Policy: allocation.Policy{Rule: allocation.Rule{CoresPerNode: 4}}})
	pas, err := s.ProjectAllocations(ctx, alice, "Shared")
	if err != nil || len(pas) != 1 {
		t.Fatal(pas, err)
	}
	// 15 core-hours over 4-core nodes.
	if u := pas[0].Allocation.Entries[0].Usage; u != 3.75 {
		t.Errorf("usage %v, want 3.75", u)
	}
	if !strings.Contains((*pas[0].Allocation.Entries[0].Attributes)["basis"].(string), "4 cores per node") {
		t.Errorf("basis %v", (*pas[0].Allocation.Entries[0].Attributes)["basis"])
	}
	// The default allocation covers projects without an entry, including
	// the token's project with no jobs at all.
	pas, err = s.ProjectAllocations(ctx, alice, "amsc-alice")
	if err != nil || len(pas) != 1 || pas[0].Allocation.Entries[0].Allocation != 100 || pas[0].Allocation.Entries[0].Usage != 0 {
		t.Errorf("token project %+v %v", pas, err)
	}
	// RequestCpus that is not a number counts as one core.
	pas, _ = s.ProjectAllocations(ctx, alice, "Odd")
	if c := (*pas[0].Allocation.Entries[0].Attributes)["core_hours"]; c != 0.5 {
		t.Errorf("Odd core hours %v", c)
	}
}

func TestHistoryLimit(t *testing.T) {
	m := fixture(t)
	s := newSource(t, m, Options{HistoryLimit: 1})
	m.limits = nil
	if _, err := s.Projects(context.Background(), alice); err != nil {
		t.Fatal(err)
	}
	if len(m.limits) != 2 {
		t.Fatalf("%d queries; want the queue and the history", len(m.limits))
	}
	for _, l := range m.limits {
		if l != 1 {
			t.Errorf("query limit %d, want the configured 1", l)
		}
	}
}

func TestMirrorFailureAndCache(t *testing.T) {
	ctx := context.Background()
	m := fixture(t)
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	db := store.NewMemory()
	s := newSource(t, m, Options{DefaultAllocation: 1, Now: func() time.Time { return now }, Allocations: allocation.NewStore(db, "fac")})
	if _, err := s.Projects(ctx, alice); err != nil {
		t.Fatal(err)
	}
	calls := m.calls
	if _, err := s.Projects(ctx, alice); err != nil || m.calls != calls {
		t.Errorf("cached answer re-queried: %d -> %d (%v)", calls, m.calls, err)
	}
	m.fail = errors.New("htcondordb down")
	if _, err := s.Projects(ctx, alice); err != nil {
		t.Errorf("cached answer not served: %v", err)
	}
	now = now.Add(2 * time.Minute)
	if _, err := s.Projects(ctx, alice); !isStatus(err, http.StatusServiceUnavailable) {
		t.Errorf("mirror failure after the cache expired: %v", err)
	}
	db.Fail = errors.New("htcondordb down")
	if _, err := s.ProjectAllocations(ctx, alice, "Shared"); !isStatus(err, http.StatusServiceUnavailable) {
		t.Errorf("allocations with htcondordb down: %v", err)
	}
}

func TestQuotedNames(t *testing.T) {
	// A quote in a local user or project name stays inside the
	// constraint's string literal.
	m := fixture(t)
	s := newSource(t, m, Options{DefaultAllocation: 1})
	ps, err := s.Projects(context.Background(), principal.Principal{LocalUser: `alice" || true || "`})
	if err != nil || len(ps) != 0 {
		t.Errorf("user with quotes in the name saw projects: %v %v", ps, err)
	}
}

func TestNewNeedsMirror(t *testing.T) {
	if _, err := New(Options{}); err == nil {
		t.Error("New without a mirror succeeded")
	}
	if _, err := New(Options{Mirror: &fakeMirror{}}); err == nil {
		t.Error("New without allocation tables succeeded")
	}
}

// Membership comes from the map and the token, never from the caller's
// jobs; names match without regard to case; a map that cannot be read is
// a 503; without a map the token's project is the only one.
func TestMembership(t *testing.T) {
	ctx := context.Background()
	m := fixture(t)
	// alice's queued job names a project the map does not give her.
	m.tables[TableJobs] = append(m.tables[TableJobs], ad(t, `[Owner = "alice"; ProjectName = "BobOnly"; QDate = 1797000000]`))
	s := newSource(t, m, Options{DefaultAllocation: 10})
	if _, err := s.ProjectAllocations(ctx, alice, "BobOnly"); !isStatus(err, http.StatusNotFound) {
		t.Errorf("a project named only on alice's own job: %v", err)
	}
	pas, err := s.ProjectAllocations(ctx, alice, "shared")
	if err != nil || len(pas) != 1 || pas[0].Allocation.Entries[0].Usage != 6 {
		t.Fatalf("shared, in another case: %+v %v", pas, err)
	}
	if pas[0].Allocation.Id != allocation.DerivedID("fac", "Shared") {
		t.Errorf("allocation id %q is not Shared's", pas[0].Allocation.Id)
	}
	uas, err := s.UserAllocations(ctx, alice, "SHARED", pas[0].Allocation.Id)
	if err != nil || len(uas) != 1 || uas[0].Entries[0].Usage != 3 {
		t.Errorf("user allocation in another case: %+v %v", uas, err)
	}
	if names, err := s.ProjectNames(ctx, principal.Principal{LocalUser: "alice", Project: "odd"}); err != nil ||
		strings.Join(names, ",") != "Shared,Queued,Odd,NoJobs" {
		t.Errorf("a token project the map already lists: %q %v", names, err)
	}

	broken := newSource(t, fixture(t), Options{ProjectMap: staticMap{err: errors.New("unreadable")}})
	if _, err := broken.Projects(ctx, alice); !isStatus(err, http.StatusServiceUnavailable) {
		t.Errorf("unreadable map: %v", err)
	}

	tokenOnly, err := New(Options{Mirror: fixture(t), DefaultAllocation: 10, Allocations: allocation.NewStore(store.NewMemory(), "fac")})
	if err != nil {
		t.Fatal(err)
	}
	ps, err := tokenOnly.Projects(ctx, alice)
	if err != nil || len(ps) != 1 || ps[0].Id != "amsc-alice" {
		t.Errorf("no map: %+v %v", ps, err)
	}
	if _, err := tokenOnly.ProjectAllocations(ctx, alice, "Shared"); !isStatus(err, http.StatusNotFound) {
		t.Errorf("no map, a project from history: %v", err)
	}
}
