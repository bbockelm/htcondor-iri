package status

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bbockelm/htcondor-iri/api"
	"github.com/bbockelm/htcondor-iri/iri"
	"github.com/bbockelm/htcondor-iri/store"
)

var t0 = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

// clock is a settable clock.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// computeFake is a compute probe whose answer the test sets, counting calls.
type computeFake struct {
	mu    sync.Mutex
	p     Probe
	calls int
}

func (f *computeFake) probe(context.Context) Probe {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.p
}

func (f *computeFake) set(p Probe) { f.mu.Lock(); f.p = p; f.mu.Unlock() }

type fixture struct {
	svc     *Service
	db      *store.Memory
	st      *store.Store
	clk     *clock
	compute *computeFake
	fsState map[string]Probe
}

const (
	pool    = "pool-id"
	home    = "home-id"
	scratch = "scratch-id"
	dtn     = "dtn-id"
)

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{
		db:      store.NewMemory(),
		clk:     &clock{t: t0},
		compute: &computeFake{p: Probe{Status: api.Up}},
		fsState: map[string]Probe{"/home": {Status: api.Up}, "/scratch": {Status: api.Up}},
	}
	f.st = store.New(f.db)
	var mu sync.Mutex
	svc, err := New(Options{
		Store: f.st,
		Resources: []Resource{
			{ID: pool, Kind: Compute},
			{ID: home, Kind: Filesystem, Root: "/home"},
			{ID: scratch, Kind: Filesystem, Root: "/scratch"},
			{ID: dtn, Kind: Other},
		},
		Compute: f.compute.probe,
		Filesystem: func(_ context.Context, root string) Probe {
			mu.Lock()
			defer mu.Unlock()
			return f.fsState[root]
		},
		IDNamespace: "facility",
		Now:         f.clk.now,
		Logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	f.svc = svc
	return f
}

// expire moves the clock past every cache.
func (f *fixture) expire() { f.clk.add(time.Minute) }

func (f *fixture) statuses(t *testing.T) map[string]api.Status {
	t.Helper()
	st, err := f.svc.ResourceStatus(context.Background(), []string{pool, home, scratch, dtn})
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func TestLiveStatus(t *testing.T) {
	f := newFixture(t)
	got := f.statuses(t)
	want := map[string]api.Status{pool: api.Up, home: api.Up, scratch: api.Up}
	if len(got) != len(want) {
		t.Fatalf("statuses %v, want %v (dtn left out as unknown)", got, want)
	}
	for id, s := range want {
		if got[id] != s {
			t.Errorf("%s = %q, want %q", id, got[id], s)
		}
	}

	f.compute.set(Probe{api.Degraded, "the pool has no execute slots"})
	f.fsState["/scratch"] = Probe{api.Down, "the filesystem root is missing"}
	// Within the probe TTL the old answers stand.
	if got := f.statuses(t); got[pool] != api.Up || got[scratch] != api.Up {
		t.Errorf("probe re-run inside its TTL: %v", got)
	}
	f.expire()
	if got := f.statuses(t); got[pool] != api.Degraded || got[scratch] != api.Down || got[home] != api.Up {
		t.Errorf("after expiry: %v", got)
	}
	if f.compute.calls != 2 {
		t.Errorf("compute probe ran %d times, want 2", f.compute.calls)
	}
}

func TestEventsSetStatus(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	end := t0.Add(2 * time.Hour)
	in := store.Incident{ID: "inc", Name: "Maintenance", Status: api.Down, Type: api.Planned, Resolution: api.ResolutionPending,
		Start: t0.Add(time.Hour), End: &end, LastModified: t0, ResourceIDs: []string{pool}}
	if err := f.st.PutIncident(ctx, in); err != nil {
		t.Fatal(err)
	}
	if err := f.st.PutEvents(ctx,
		store.Event{ID: "e-start", Status: api.Down, OccurredAt: t0.Add(time.Hour), ResourceID: pool, IncidentID: "inc"},
		// Outside any incident: the latest event for home.
		store.Event{ID: "e-home-1", Status: api.Down, OccurredAt: t0.Add(-2 * time.Hour), ResourceID: home},
		store.Event{ID: "e-home-2", Status: api.Degraded, OccurredAt: t0.Add(-time.Hour), ResourceID: home},
		// An up event never hides a failing probe.
		store.Event{ID: "e-scratch", Status: api.Up, OccurredAt: t0.Add(-time.Hour), ResourceID: scratch},
		// dtn has no probe: its event alone decides.
		store.Event{ID: "e-dtn", Status: api.Degraded, OccurredAt: t0.Add(-time.Hour), ResourceID: dtn},
	); err != nil {
		t.Fatal(err)
	}
	f.fsState["/scratch"] = Probe{Status: api.Down}

	got := f.statuses(t)
	if got[pool] != api.Up {
		t.Errorf("pool before the planned start = %q, want up (the event has not occurred)", got[pool])
	}
	if got[home] != api.Degraded || got[scratch] != api.Down || got[dtn] != api.Degraded {
		t.Errorf("statuses %v", got)
	}

	f.clk.add(90 * time.Minute) // inside the incident
	if got := f.statuses(t); got[pool] != api.Down {
		t.Errorf("pool during the incident = %q, want down", got[pool])
	}
	f.clk.add(time.Hour) // past its end: finished, its events no longer count
	if got := f.statuses(t); got[pool] != api.Up {
		t.Errorf("pool after the incident = %q, want up", got[pool])
	}
}

func TestResolvedIncidentReleasesStatus(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	in := store.Incident{ID: "inc", Name: "Outage", Status: api.Down, Type: api.Unplanned, Resolution: api.ResolutionUnresolved,
		Start: t0.Add(-time.Hour), LastModified: t0, ResourceIDs: []string{home}}
	_ = f.st.PutIncident(ctx, in)
	_ = f.st.PutEvents(ctx, store.Event{ID: "e1", Status: api.Down, OccurredAt: in.Start, ResourceID: home, IncidentID: "inc"})
	if got := f.statuses(t); got[home] != api.Down {
		t.Fatalf("home during the outage = %q", got[home])
	}
	in.Resolution = api.ResolutionCompleted
	_ = f.st.PutIncident(ctx, in)
	f.expire()
	if got := f.statuses(t); got[home] != api.Up {
		t.Errorf("home after resolution = %q, want up", got[home])
	}
}

func TestGeneratedIncident(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	_ = f.st.PutIncident(ctx, store.Incident{ID: "old", Name: "Old", Status: api.Up, Type: api.Planned,
		Resolution: api.ResolutionCompleted, Start: t0.Add(-48 * time.Hour), LastModified: t0, ResourceIDs: []string{home}})

	list, err := f.svc.Incidents(ctx, api.GetIncidentsParams{})
	if err != nil || len(list) != 1 {
		t.Fatalf("incidents while up: %d %v", len(list), err)
	}

	f.compute.set(Probe{api.Down, "the schedd does not answer"})
	f.expire()
	list, err = f.svc.Incidents(ctx, api.GetIncidentsParams{})
	if err != nil || len(list) != 2 {
		t.Fatalf("incidents while down: %d %v", len(list), err)
	}
	gen := list[0]
	if gen.Incident.Status != api.Down || gen.Incident.Type != api.Unplanned || gen.Incident.Resolution != api.ResolutionUnresolved ||
		len(gen.ResourceIDs) != 1 || gen.ResourceIDs[0] != pool || !gen.Incident.Start.Equal(f.clk.now()) {
		t.Errorf("generated incident %+v", gen)
	}
	if !strings.Contains(*gen.Incident.Description, "the schedd does not answer") {
		t.Errorf("description %q", *gen.Incident.Description)
	}
	// The same incident, same id, while the schedd stays down.
	f.expire()
	again, err := f.svc.Incident(ctx, gen.Incident.Id)
	if err != nil || !again.Incident.Start.Equal(gen.Incident.Start) {
		t.Errorf("generated incident not stable: %+v %v", again, err)
	}
	if got := f.statuses(t); got[pool] != api.Down {
		t.Errorf("pool = %q", got[pool])
	}

	f.compute.set(Probe{Status: api.Up})
	f.expire()
	if _, err := f.svc.Incident(ctx, gen.Incident.Id); !isStatus(err, http.StatusNotFound) {
		t.Errorf("generated incident after recovery: %v", err)
	}
}

func isStatus(err error, code int) bool {
	var e *iri.Error
	return errors.As(err, &e) && e.Status == code
}

func TestStoreOutage(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	f.db.Fail = errors.New("htcondordb down")
	if _, err := f.svc.Incidents(ctx, api.GetIncidentsParams{}); !isStatus(err, http.StatusServiceUnavailable) {
		t.Errorf("incidents with no records ever read: %v", err)
	}
	if _, err := f.svc.Events(ctx, api.GetEventsByIncidentParams{}); !isStatus(err, http.StatusServiceUnavailable) {
		t.Errorf("events: %v", err)
	}
	// Live answers still come back.
	if got := f.statuses(t); got[pool] != api.Up {
		t.Errorf("status during outage: %v", got)
	}

	f.db.Fail = nil
	_ = f.st.PutEvents(ctx, store.Event{ID: "e1", Status: api.Degraded, OccurredAt: t0.Add(-time.Minute), ResourceID: home})
	f.expire()
	if list, err := f.svc.Events(ctx, api.GetEventsByIncidentParams{}); err != nil || len(list) != 1 {
		t.Fatalf("events after recovery: %v %v", list, err)
	}
	f.db.Fail = errors.New("htcondordb down again")
	f.expire()
	if list, err := f.svc.Events(ctx, api.GetEventsByIncidentParams{}); err != nil || len(list) != 1 {
		t.Errorf("events are not served from the last read: %v %v", list, err)
	}
}

func TestEventLookups(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	_ = f.st.PutIncident(ctx, store.Incident{ID: "inc", Name: "X", Status: api.Down, Type: api.Unplanned,
		Resolution: api.ResolutionUnresolved, Start: t0.Add(-time.Hour), LastModified: t0, ResourceIDs: []string{pool, home}})
	_ = f.st.PutEvents(ctx,
		store.Event{ID: "e2", Status: api.Down, OccurredAt: t0.Add(-30 * time.Minute), ResourceID: home, IncidentID: "inc"},
		store.Event{ID: "e1", Status: api.Down, OccurredAt: t0.Add(-time.Hour), ResourceID: pool, IncidentID: "inc"},
		store.Event{ID: "e3", Status: api.Up, OccurredAt: t0.Add(-10 * time.Minute), ResourceID: scratch},
	)
	in, err := f.svc.Incident(ctx, "inc")
	if err != nil || strings.Join(in.EventIDs, ",") != "e1,e2" {
		t.Errorf("incident events (oldest first): %v %v", in.EventIDs, err)
	}
	incID := "inc"
	evs, err := f.svc.Events(ctx, api.GetEventsByIncidentParams{IncidentId: &incID})
	if err != nil || len(evs) != 2 || evs[0].Event.Id != "e2" {
		t.Errorf("events of inc: %+v %v", evs, err)
	}
	ev, err := f.svc.Event(ctx, "e3")
	if err != nil || ev.ResourceID != scratch || ev.IncidentID != "" {
		t.Errorf("event e3: %+v %v", ev, err)
	}
	if _, err := f.svc.Event(ctx, "nope"); !isStatus(err, http.StatusNotFound) {
		t.Errorf("missing event: %v", err)
	}
	if _, err := f.svc.Incident(ctx, "nope"); !isStatus(err, http.StatusNotFound) {
		t.Errorf("missing incident: %v", err)
	}
}

// TestThroughHandler serves the status group from Service and checks the
// JSON a client sees.
func TestThroughHandler(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	f.clk.t = time.Now().UTC().Truncate(time.Second)
	_ = f.st.PutIncident(ctx, store.Incident{ID: "inc", Name: "Outage", Description: "disk", Status: api.Down, Type: api.Unplanned,
		Resolution: api.ResolutionUnresolved, Start: f.clk.now().Add(-time.Hour), LastModified: f.clk.now(), ResourceIDs: []string{home}})
	_ = f.st.PutEvents(ctx, store.Event{ID: "ev", Name: "Outage", Status: api.Down, OccurredAt: f.clk.now().Add(-time.Hour),
		ResourceID: home, IncidentID: "inc"})
	h := iri.New(iri.Deps{
		Catalog: iri.Catalog{
			Facility: iri.FacilityInfo{ID: "fac", Name: "F", LastModified: t0},
			Sites:    []iri.SiteInfo{{ID: "site", Name: "S", LastModified: t0}},
			Resources: []iri.ResourceInfo{
				{ID: pool, Name: "pool", Type: iri.TypeComputeSystem, Kind: iri.KindCompute, SiteID: "site", LastModified: t0},
				{ID: home, Name: "home", Type: iri.TypeStorageFilesystem, Kind: iri.KindFilesystem, SiteID: "site", LastModified: t0},
			},
		},
		Status: f.svc,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	srv := httptest.NewServer(h)
	defer srv.Close()
	get := func(path string, v any) {
		t.Helper()
		resp, err := http.Get(srv.URL + "/api/v2" + path)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			b, _ := io.ReadAll(resp.Body)
			t.Fatalf("GET %s: %d %s", path, resp.StatusCode, b)
		}
		if err := json.NewDecoder(resp.Body).Decode(v); err != nil {
			t.Fatal(err)
		}
	}
	var incidents []map[string]any
	get("/status/incidents", &incidents)
	if len(incidents) != 1 || incidents[0]["id"] != "inc" || incidents[0]["status"] != "down" {
		t.Fatalf("incidents %v", incidents)
	}
	if uris, _ := incidents[0]["event_uris"].([]any); len(uris) != 1 || !strings.HasSuffix(uris[0].(string), "/status/events/ev") {
		t.Errorf("event_uris %v", incidents[0]["event_uris"])
	}
	var resources []map[string]any
	get("/status/resources?resource_type=urn:doe-iri:resource:storage", &resources)
	if len(resources) != 1 || resources[0]["name"] != "home" || resources[0]["current_status"] != "down" {
		t.Errorf("storage resources %v", resources)
	}
	var ev map[string]any
	get("/status/events/ev", &ev)
	if !strings.HasSuffix(ev["incident_uri"].(string), "/status/incidents/inc") {
		t.Errorf("event %v", ev)
	}
}

func TestRootProbe(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	p := RootProbe()
	cases := map[string]api.Status{
		dir:                           api.Up,
		filepath.Join(dir, "missing"): api.Down,
		file:                          api.Down,
	}
	for root, want := range cases {
		if got := p(ctx, root); got.Status != want {
			t.Errorf("%s: %+v, want %s", root, got, want)
		}
	}
}

func TestNewNeedsStore(t *testing.T) {
	if _, err := New(Options{}); err == nil {
		t.Error("New without a store succeeded")
	}
}

func TestOverrideReplacesStatus(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	f.fsState["/scratch"] = Probe{Status: api.Down}
	if err := f.st.PutEvents(ctx, store.Event{ID: "e-dtn", Status: api.Degraded, OccurredAt: t0.Add(-time.Hour), ResourceID: dtn}); err != nil {
		t.Fatal(err)
	}
	for _, o := range []store.Override{
		{ResourceID: pool, Status: api.Down, Reason: "drained", Since: t0},
		// An override of up hides a failing probe.
		{ResourceID: scratch, Status: api.Up, Since: t0},
		{ResourceID: dtn, Status: api.Unknown, Since: t0},
	} {
		if err := f.st.PutOverride(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	got := f.statuses(t)
	want := map[string]api.Status{pool: api.Down, home: api.Up, scratch: api.Up}
	if len(got) != len(want) {
		t.Errorf("statuses %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q (all: %v)", k, got[k], v, got)
		}
	}
	// Cleared, the probes and events decide again (after the cache, or at
	// once after Invalidate).
	for _, id := range []string{pool, scratch, dtn} {
		if err := f.st.DeleteOverride(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	if got := f.statuses(t); got[pool] != api.Down {
		t.Errorf("the cached records changed before their TTL: %v", got)
	}
	f.svc.Invalidate()
	if got := f.statuses(t); got[pool] != api.Up || got[scratch] != api.Down || got[dtn] != api.Degraded {
		t.Errorf("after clearing: %v", got)
	}
}

// tableDown is a store one of whose tables cannot be read.
type tableDown struct {
	*store.Memory
	mu    sync.Mutex
	table string
}

func (d *tableDown) set(table string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.table = table
}

func (d *tableDown) Query(ctx context.Context, table, constraint string, limit int) ([]string, error) {
	d.mu.Lock()
	down := table == d.table
	d.mu.Unlock()
	if down {
		return nil, errors.New("this table cannot be read")
	}
	return d.Memory.Query(ctx, table, constraint, limit)
}

// TestOverridesUnreadable: when the service table cannot be read,
// incidents and events are still served, and the last overrides read
// stay; after Invalidate, a failed read keeps the last records.
func TestOverridesUnreadable(t *testing.T) {
	ctx := context.Background()
	db := &tableDown{Memory: store.NewMemory()}
	st := store.New(db)
	clk := &clock{t: t0}
	svc, err := New(Options{Store: st, Resources: []Resource{{ID: dtn, Kind: Other}}, Now: clk.now,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PutIncident(ctx, store.Incident{ID: "inc", Name: "x", Status: api.Down, Type: api.Unplanned,
		Resolution: api.ResolutionUnresolved, Start: t0.Add(-time.Hour), ResourceIDs: []string{dtn}}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutOverride(ctx, store.Override{ResourceID: dtn, Status: api.Degraded, Since: t0}); err != nil {
		t.Fatal(err)
	}
	if got, _ := svc.ResourceStatus(ctx, []string{dtn}); got[dtn] != api.Degraded {
		t.Fatalf("override: %v", got)
	}
	db.set(store.ServiceTable)
	clk.add(time.Minute)
	if list, err := svc.Incidents(ctx, api.GetIncidentsParams{}); err != nil || len(list) != 1 {
		t.Errorf("incidents with the service table unreadable: %v %v", list, err)
	}
	if got, _ := svc.ResourceStatus(ctx, []string{dtn}); got[dtn] != api.Degraded {
		t.Errorf("the last override read is gone: %v", got)
	}
	// The incidents table down after an Invalidate: the last records.
	db.set(store.IncidentsTable)
	svc.Invalidate()
	if list, err := svc.Incidents(ctx, api.GetIncidentsParams{}); err != nil || len(list) != 1 {
		t.Errorf("incidents after Invalidate with the table down: %v %v", list, err)
	}
}
