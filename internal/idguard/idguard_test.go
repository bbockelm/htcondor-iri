package idguard

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/bbockelm/htcondor-iri/api"
	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/store"
)

type params map[string]string

func (p params) Get(k string) (string, bool) {
	for kk, v := range p {
		if strings.EqualFold(kk, k) {
			return v, true
		}
	}
	return "", false
}

// fakeJobs counts IriResource values per table and constraint kind.
type fakeJobs struct {
	jobs, tasks map[string]int
	calls       []string
	fail        error
}

func (f *fakeJobs) CountBy(_ context.Context, table, constraint, attr string) (map[string]int, error) {
	f.calls = append(f.calls, table+": "+constraint)
	if attr != "IriResource" {
		return nil, errors.New("attr " + attr)
	}
	if f.fail != nil && table == "history" {
		return nil, f.fail
	}
	if table == "history" && !strings.Contains(constraint, "EnteredCurrentStatus >= ") {
		return nil, errors.New("history read without a window")
	}
	if strings.HasPrefix(constraint, "IriTask") {
		return f.tasks, nil
	}
	return f.jobs, nil
}

const (
	oldPool = "11111111-1111-4111-8111-111111111111"
	lost    = "22222222-2222-4222-8222-222222222222"
	taskFS  = "33333333-3333-4333-8333-333333333333"
)

// configured is a deployment whose compute resource was renamed from
// pool to cluster: the server seeded cluster with a new id.
func configured(t *testing.T, kv ...string) (*config.Config, map[string]string) {
	t.Helper()
	p := params{
		"IRI_FACILITY_NAME": "Test", "IRI_FACILITY_SHORT_NAME": "test", "IRI_STATE_DIR": t.TempDir(),
		"IRI_COMPUTE_RESOURCES": "cluster", "IRI_FILESYSTEMS": "home scratch",
		"IRI_FILESYSTEM_home_ROOT": "/home", "IRI_FILESYSTEM_scratch_ROOT": "/scratch",
	}
	for i := 0; i+1 < len(kv); i += 2 {
		p[kv[i]] = kv[i+1]
	}
	cfg, err := config.FromParams(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.ResolveIDs(true); err != nil {
		t.Fatal(err)
	}
	stored, err := config.IDStore{Path: cfg.IDsPath()}.Read()
	if err != nil {
		t.Fatal(err)
	}
	return cfg, stored
}

func TestCollect(t *testing.T) {
	db := store.NewMemory()
	st := store.New(db)
	ctx := context.Background()
	now := time.Unix(1_800_000_000, 0).UTC()
	in := store.Incident{ID: "in1", Name: "x", Status: api.Down, Type: api.Unplanned, Resolution: api.ResolutionUnresolved,
		Start: now, LastModified: now, ResourceIDs: []string{oldPool, lost, oldPool}}
	if err := st.PutIncident(ctx, in); err != nil {
		t.Fatal(err)
	}
	if err := st.PutEvents(ctx,
		store.Event{ID: "e1", Status: api.Down, OccurredAt: now, ResourceID: oldPool},
		store.Event{ID: "e2", Status: api.Up, OccurredAt: now, ResourceID: oldPool}); err != nil {
		t.Fatal(err)
	}
	if err := db.Put(ctx, store.ServiceTable, map[string]string{
		"override:" + lost: `MyType = "IriStatusOverride"` + "\n" + `ResourceId = "` + lost + `"`,
		"mode":             `MyType = "IriServiceMode"` + "\n" + `Mode = "normal"`,
	}); err != nil {
		t.Fatal(err)
	}
	jobs := &fakeJobs{jobs: map[string]int{oldPool: 3}, tasks: map[string]int{taskFS: 2}}
	refs, err := Collect(ctx, Sources{DB: db, Jobs: jobs, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	// Queue and history: 3 + 3 jobs, 2 + 2 tasks.
	want := map[string]Uses{
		oldPool: {Incidents: 1, Events: 2, Jobs: 6},
		lost:    {Incidents: 1, Overrides: 1},
		taskFS:  {Tasks: 4},
	}
	if len(refs) != len(want) || len(jobs.calls) != 4 {
		t.Fatalf("refs %v, calls %q", refs, jobs.calls)
	}
	for id, u := range want {
		if refs[id] == nil || *refs[id] != u {
			t.Errorf("%s: %+v, want %+v", id, refs[id], u)
		}
	}
	if got := refs[oldPool].String(); got != "1 incident, 2 events, 6 jobs" {
		t.Errorf("String = %q", got)
	}
	// A source that fails: what was read is returned, with the error.
	jobs.fail = errors.New("history down")
	refs, err = Collect(ctx, Sources{DB: db, Jobs: jobs})
	if err == nil || refs[oldPool] == nil || refs[oldPool].Incidents != 1 {
		t.Errorf("partial: %v %v", refs, err)
	}
}

func TestFind(t *testing.T) {
	cfg, stored := configured(t)
	clusterID := cfg.Compute[0].ID
	cases := 0
	check := func(name string, orphans []Orphan, want ...string) {
		t.Helper()
		cases++
		// One orphan whose fix says every want; none when no want.
		if n := min(len(want), 1); len(orphans) != n {
			t.Fatalf("%s: %d orphans %+v, want %d", name, len(orphans), orphans, n)
		}
		for _, w := range want {
			if !strings.Contains(orphans[0].Fix, w) {
				t.Errorf("%s: fix %q lacks %q", name, orphans[0].Fix, w)
			}
		}
	}

	// Nothing references a missing id.
	check("clean", Find(cfg, stored, Refs{clusterID: {Jobs: 4}}))

	// pool's old id is in ids.json under compute/pool, no longer
	// configured; cluster was seeded: rename with -replace, or the knob.
	stored["compute/pool"] = oldPool
	refs := Refs{oldPool: {Incidents: 1, Jobs: 2}}
	o := Find(cfg, stored, refs)
	check("renamed after seeding", o, "htcondor-iri resource rename -replace compute/pool compute/cluster", "IRI_COMPUTE_cluster_ID = "+oldPool)
	if o[0].Key != "compute/pool" || !strings.Contains(o[0].String(), "1 incident, 2 jobs") || !strings.Contains(o[0].String(), "compute/pool, which is not configured") {
		t.Errorf("warning: %s", o[0])
	}

	// The same before anything seeded cluster: a plain rename.
	delete(stored, "compute/cluster")
	check("renamed before seeding", Find(cfg, stored, refs), "htcondor-iri resource rename compute/pool compute/cluster")
	stored["compute/cluster"] = clusterID

	// An id no key holds, named by jobs: the one compute resource's knob.
	check("lost file", Find(cfg, stored, Refs{lost: {Jobs: 1}}), "set IRI_COMPUTE_cluster_ID = "+lost)

	// Named by tasks: a filesystem, of which there are two.
	check("lost filesystem", Find(cfg, stored, Refs{lost: {Tasks: 1}}), "IRI_FILESYSTEM_<name>_ID = "+lost)

	// A configured key whose file id an override hides.
	cfg2, stored2 := configured(t, "IRI_COMPUTE_cluster_ID", lost)
	stored2["compute/cluster"] = clusterID // saved before the knob was set
	check("override hides the file", Find(cfg2, stored2, Refs{clusterID: {Events: 1}}), "remove IRI_COMPUTE_cluster_ID")

	// An overridden target: change its knob.
	stored2["compute/pool"] = oldPool
	check("overridden target", Find(cfg2, stored2, Refs{oldPool: {Jobs: 1}}), "set IRI_COMPUTE_cluster_ID = "+oldPool)

	// Sorted by uses.
	o = Find(cfg, stored, Refs{lost: {Jobs: 1}, oldPool: {Jobs: 5, Incidents: 1}})
	Sort(o)
	if o[0].ID != oldPool {
		t.Errorf("sort: %+v", o)
	}
	if cases != 7 {
		t.Fatal(cases)
	}
}
