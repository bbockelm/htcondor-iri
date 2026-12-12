package admin

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/audit"

	"github.com/bbockelm/htcondor-iri/api"
	"github.com/bbockelm/htcondor-iri/identity"
	"github.com/bbockelm/htcondor-iri/iri"
	"github.com/bbockelm/htcondor-iri/store"
)

var t0 = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

const (
	poolID = "pool-id"
	homeID = "home-id"
)

// clock is a settable clock.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// journal collects audit events.
type journal struct {
	mu  sync.Mutex
	evs []audit.AppEvent
}

func (j *journal) record(_ context.Context, e audit.AppEvent) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.evs = append(j.evs, e)
}

func (j *journal) all() []audit.AppEvent {
	j.mu.Lock()
	defer j.mu.Unlock()
	return append([]audit.AppEvent(nil), j.evs...)
}

func (j *journal) last(t *testing.T) audit.AppEvent {
	t.Helper()
	evs := j.all()
	if len(evs) == 0 {
		t.Fatal("no audit event recorded")
	}
	return evs[len(evs)-1]
}

// testIssuer is the issuer of the provider that takes links.
const testIssuer = "https://cilogon.example.org"

type fixture struct {
	links   *identity.Store
	db      *store.Memory
	st      *store.Store
	svc     *Service
	clk     *clock
	j       *journal
	changes int
}

func newFixture(t *testing.T, db *store.Memory) *fixture {
	t.Helper()
	if db == nil {
		db = store.NewMemory()
	}
	f := newFixtureOn(t, db)
	f.db = db
	return f
}

// newFixtureOn is newFixture over any DB.
func newFixtureOn(t *testing.T, db store.DB) *fixture {
	t.Helper()
	f := &fixture{st: store.New(db), clk: &clock{t: t0}, j: &journal{}}
	f.links = identity.NewStore(store.NewMemory(), -1, f.clk.now)
	linker := identity.NewLinker(identity.LinkerOptions{
		Store:   f.links,
		Enabled: func(p string) (string, bool) { return testIssuer, p == "cilogon" },
		Record:  f.j.record,
		Now:     f.clk.now,
	})
	svc, err := New(Options{
		Identities: &Identities{Linker: linker, Providers: func() map[string]string { return map[string]string{"cilogon": testIssuer} }},
		Store:      f.st,
		Resources:  []Resource{{ID: poolID, Name: "pool", Kind: "compute"}, {ID: homeID, Name: "home", Kind: "filesystem"}},
		Record:     f.j.record,
		OnChange:   func() { f.changes++ },
		Now:        f.clk.now,
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	f.svc = svc
	return f
}

var (
	ctx  = context.Background()
	api1 = Caller{Surface: SurfaceAPI, User: "ops", Peer: "192.0.2.1:5000", RequestID: "req-1"}
	cli  = Caller{Surface: SurfaceCLI, User: "root"}
)

func ptr[T any](v T) *T { return &v }

// eventually polls cond until it holds, failing t after 10 seconds.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting: %s", what)
		}
		<-tick.C
	}
}

// checkProblem asserts err is an *iri.Error with status naming field.
func checkProblem(t *testing.T, err error, status int, field string) {
	t.Helper()
	var e *iri.Error
	if !errors.As(err, &e) || e.Status != status {
		t.Fatalf("error %v, want a %d", err, status)
	}
	if field == "" {
		return
	}
	for _, p := range e.InvalidParams {
		if p.Name == field {
			return
		}
	}
	t.Errorf("error %q names %+v, not %s", e.Detail, e.InvalidParams, field)
}

func TestIncidentOperations(t *testing.T) {
	f := newFixture(t, nil)
	inc, err := f.svc.OpenIncident(ctx, api1, IncidentInput{Name: "Outage", Resources: []string{"pool", homeID, "POOL"}})
	if err != nil {
		t.Fatal(err)
	}
	if inc.Status != api.Down || inc.Type != api.Unplanned || inc.Resolution != api.ResolutionUnresolved || !inc.Start.Equal(t0) ||
		strings.Join(inc.ResourceIDs, ",") != poolID+","+homeID {
		t.Errorf("opened %+v", inc)
	}
	e := f.j.last(t)
	if e.Type != AuditIncident || e.Outcome != audit.OutcomeSuccess || e.Subject != inc.ID || e.Actor != "ops" ||
		e.Details["Via"] != SurfaceAPI || e.Details["Action"] != "open" || e.Details["Events"] != int64(2) || e.Details["RequestID"] != "req-1" {
		t.Errorf("open event %+v", e)
	}

	planned, err := f.svc.OpenIncident(ctx, cli, IncidentInput{Name: "Later", Type: "planned", Start: ptr(t0.Add(time.Hour)), Resources: []string{"home"}})
	if err != nil || planned.Resolution != api.ResolutionPending {
		t.Errorf("planned: %+v %v", planned, err)
	}

	up, err := f.svc.UpdateIncident(ctx, api1, inc.ID, IncidentChange{Status: ptr("degraded"), SetEnd: true, End: ptr(t0.Add(2 * time.Hour))})
	if err != nil || up.Status != api.Degraded || up.End == nil {
		t.Fatalf("update: %+v %v", up, err)
	}
	if e := f.j.last(t); e.Details["Events"] != int64(2) || e.Details["Action"] != "update" {
		t.Errorf("update event %+v", e)
	}
	if _, err := f.svc.UpdateIncident(ctx, api1, inc.ID, IncidentChange{Name: ptr("Renamed"), SetEnd: true}); err != nil {
		t.Fatal(err)
	}
	got, _ := f.st.Incident(ctx, inc.ID)
	if got.Name != "Renamed" || got.End != nil {
		t.Errorf("rename and open end: %+v", got)
	}
	if e := f.j.last(t); e.Details["Events"] != int64(0) {
		t.Errorf("no status change, events %v", e.Details["Events"])
	}

	res, err := f.svc.ResolveIncident(ctx, api1, inc.ID, Resolution{})
	if err != nil || res.Resolution != api.ResolutionCompleted || res.Status != api.Up || res.End == nil {
		t.Fatalf("resolve: %+v %v", res, err)
	}
	evs, _ := f.st.Events(ctx)
	// 2 at open, 1 for the planned one, 2 at the status change, 2 at resolve.
	if len(evs) != 7 {
		t.Errorf("%d events stored, want 7", len(evs))
	}

	ev, err := f.svc.AddEvent(ctx, api1, EventInput{Resource: "pool", Status: "degraded", Incident: inc.ID})
	if err != nil || ev.Name != "Renamed" || ev.IncidentID != inc.ID {
		t.Errorf("event %+v %v", ev, err)
	}
	if e := f.j.last(t); e.Type != AuditEvent || e.Details["Resource"] != poolID || e.Details["Incident"] != inc.ID {
		t.Errorf("event audit %+v", e)
	}
	if n := len(f.j.all()); n != 6 {
		t.Errorf("%d audit events for 6 operations", n)
	}
	if f.changes != 6 {
		t.Errorf("OnChange called %d times for 6 changes", f.changes)
	}
}

func TestValidation(t *testing.T) {
	f := newFixture(t, nil)
	open, _ := f.svc.OpenIncident(ctx, api1, IncidentInput{Name: "x", Resources: []string{"pool"}})
	before := len(f.j.all())
	cases := []struct {
		name   string
		run    func() error
		status int
		field  string
	}{
		{"no name", func() error {
			_, err := f.svc.OpenIncident(ctx, api1, IncidentInput{Resources: []string{"pool"}})
			return err
		}, 422, "name"},
		{"no resources", func() error {
			_, err := f.svc.OpenIncident(ctx, api1, IncidentInput{Name: "x"})
			return err
		}, 422, "resources"},
		{"unknown resource", func() error {
			_, err := f.svc.OpenIncident(ctx, api1, IncidentInput{Name: "x", Resources: []string{"nope"}})
			return err
		}, 422, "resources"},
		{"bad status", func() error {
			_, err := f.svc.OpenIncident(ctx, api1, IncidentInput{Name: "x", Status: "sideways", Resources: []string{"pool"}})
			return err
		}, 422, "status"},
		{"end before start", func() error {
			_, err := f.svc.OpenIncident(ctx, api1, IncidentInput{Name: "x", End: ptr(t0.Add(-time.Hour)), Resources: []string{"pool"}})
			return err
		}, 422, "end"},
		{"long name", func() error {
			_, err := f.svc.OpenIncident(ctx, api1, IncidentInput{Name: strings.Repeat("n", 201), Resources: []string{"pool"}})
			return err
		}, 422, "name"},
		{"update closes", func() error {
			_, err := f.svc.UpdateIncident(ctx, api1, open.ID, IncidentChange{Resolution: ptr("completed")})
			return err
		}, 422, "resolution"},
		{"update missing", func() error {
			_, err := f.svc.UpdateIncident(ctx, api1, "missing", IncidentChange{Status: ptr("up")})
			return err
		}, 404, ""},
		{"resolve missing", func() error {
			_, err := f.svc.ResolveIncident(ctx, api1, "missing", Resolution{})
			return err
		}, 404, ""},
		{"resolve as pending", func() error {
			_, err := f.svc.ResolveIncident(ctx, api1, open.ID, Resolution{Resolution: "pending"})
			return err
		}, 422, "resolution"},
		{"event without status", func() error {
			_, err := f.svc.AddEvent(ctx, api1, EventInput{Resource: "pool"})
			return err
		}, 422, "status"},
		{"event in a missing incident", func() error {
			_, err := f.svc.AddEvent(ctx, api1, EventInput{Resource: "pool", Status: "up", Incident: "missing"})
			return err
		}, 404, ""},
		{"override unknown resource", func() error {
			_, err := f.svc.SetResourceStatus(ctx, api1, "nope", "down", "")
			return err
		}, 422, "resource"},
		{"override bad status", func() error {
			_, err := f.svc.SetResourceStatus(ctx, api1, "pool", "sideways", "")
			return err
		}, 422, "status"},
		{"clear unknown resource", func() error {
			_, err := f.svc.ClearResourceStatus(ctx, api1, "nope")
			return err
		}, 422, "resource"},
		{"no mode", func() error {
			_, err := f.svc.SetMode(ctx, api1, ModeInput{})
			return err
		}, 422, "mode"},
		{"bad mode", func() error {
			_, err := f.svc.SetMode(ctx, api1, ModeInput{Mode: "off"})
			return err
		}, 422, "mode"},
		{"normal with a message", func() error {
			_, err := f.svc.SetMode(ctx, api1, ModeInput{Mode: "normal", Message: "back"})
			return err
		}, 422, "message"},
		{"until in the past", func() error {
			_, err := f.svc.SetMode(ctx, api1, ModeInput{Mode: "read-only", Until: ptr(t0.Add(-time.Minute))})
			return err
		}, 422, "until"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) { checkProblem(t, c.run(), c.status, c.field) })
	}
	// Each refused operation is recorded once, as a failure.
	evs := f.j.all()[before:]
	if len(evs) != len(cases) {
		t.Fatalf("%d audit events for %d refused operations", len(evs), len(cases))
	}
	for i, e := range evs {
		if e.Outcome != audit.OutcomeFailure || (e.Reason != "invalid" && e.Reason != "not_found") || e.Error == "" {
			t.Errorf("%s: audit %+v", cases[i].name, e)
		}
	}
	// Nothing was written.
	ins, _ := f.st.Incidents(ctx)
	st, _ := f.st.ServiceState(ctx)
	if len(ins) != 1 || st.Mode.Mode != store.ModeNormal || len(st.Overrides) != 0 {
		t.Errorf("refused operations wrote: %d incidents, %+v", len(ins), st)
	}
}

func TestStoreFailure(t *testing.T) {
	f := newFixture(t, nil)
	f.db.Fail = errors.New("htcondordb is down")
	_, err := f.svc.OpenIncident(ctx, api1, IncidentInput{Name: "x", Resources: []string{"pool"}})
	checkProblem(t, err, http.StatusServiceUnavailable, "")
	if e := f.j.last(t); e.Outcome != audit.OutcomeFailure || e.Reason != "store_failed" || e.Subject != "" {
		t.Errorf("audit %+v", e)
	}
	_, err = f.svc.SetMode(ctx, api1, ModeInput{Mode: "read-only"})
	checkProblem(t, err, http.StatusServiceUnavailable, "")
	if f.svc.Mode().Mode != store.ModeNormal {
		t.Errorf("a mode that was not stored applies")
	}
	if f.changes != 0 {
		t.Errorf("OnChange after failures")
	}
}

func TestOverrides(t *testing.T) {
	f := newFixture(t, nil)
	if _, err := f.svc.SetResourceStatus(ctx, api1, "pool", "down", "drained for upgrades"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.SetResourceStatus(ctx, cli, homeID, "degraded", ""); err != nil {
		t.Fatal(err)
	}
	v := f.svc.View(f.svc.State())
	if len(v.Overrides) != 2 || v.Overrides[1].ResourceName != "pool" || v.Overrides[1].Status != "down" || v.Overrides[1].Reason != "drained for upgrades" {
		t.Errorf("view %+v", v.Overrides)
	}
	if e := f.j.last(t); e.Type != AuditResourceStatus || e.Subject != homeID || e.Details["Action"] != "set" || e.Details["Via"] != SurfaceCLI {
		t.Errorf("audit %+v", e)
	}
	if _, err := f.svc.ClearResourceStatus(ctx, api1, "pool"); err != nil {
		t.Fatal(err)
	}
	// Clearing an override that is not there is not an error.
	if _, err := f.svc.ClearResourceStatus(ctx, api1, "pool"); err != nil {
		t.Fatal(err)
	}
	st, _ := f.st.ServiceState(ctx)
	if len(st.Overrides) != 1 || st.Overrides[0].ResourceID != homeID || st.Overrides[0].SetBy != "root" {
		t.Errorf("stored %+v", st.Overrides)
	}
	if v := f.svc.View(f.svc.State()); len(v.Overrides) != 1 {
		t.Errorf("this process still has %+v", v.Overrides)
	}
}

func TestReadOnlyGate(t *testing.T) {
	f := newFixture(t, nil)
	if e := f.svc.WriteGate(ctx); e != nil {
		t.Fatalf("normal mode refuses: %v", e)
	}
	if _, err := f.svc.SetMode(ctx, api1, ModeInput{Mode: "read-only", Message: "Moving the spool"}); err != nil {
		t.Fatal(err)
	}
	e := f.svc.WriteGate(ctx)
	if e == nil || e.Status != 503 || e.Header.Get("Retry-After") != "300" || !strings.Contains(e.Detail, "read-only: Moving the spool") {
		t.Fatalf("read-only gate: %+v", e)
	}
	until := t0.Add(90*time.Minute + 500*time.Millisecond)
	if _, err := f.svc.SetMode(ctx, api1, ModeInput{Mode: "read-only", Until: &until}); err != nil {
		t.Fatal(err)
	}
	f.clk.add(30 * time.Minute)
	if e := f.svc.WriteGate(ctx); e == nil || e.Header.Get("Retry-After") != "3600" || !strings.Contains(e.Detail, "2026-12-01T13:30:00Z") {
		t.Errorf("gate with until: %+v", e)
	}
	// Without an until-time, Retry-After is the default.
	if _, err := f.svc.SetMode(ctx, api1, ModeInput{Mode: "read-only"}); err != nil {
		t.Fatal(err)
	}
	if e := f.svc.WriteGate(ctx); e == nil || e.Header.Get("Retry-After") != "300" {
		t.Errorf("gate without until: %+v", e)
	}
	if _, err := f.svc.SetMode(ctx, cli, ModeInput{Mode: "normal"}); err != nil {
		t.Fatal(err)
	}
	if e := f.svc.WriteGate(ctx); e != nil {
		t.Errorf("resumed, but refused: %v", e)
	}
	e2 := f.j.last(t)
	if e2.Type != AuditMode || e2.Subject != "normal" || e2.Details["Previous"] != "read-only" || e2.Details["Via"] != SurfaceCLI {
		t.Errorf("audit %+v", e2)
	}
}

func TestMaintenance(t *testing.T) {
	f := newFixture(t, nil)
	until := t0.Add(4 * time.Hour)
	m, err := f.svc.SetMode(ctx, api1, ModeInput{Mode: "maintenance", Message: "Kernel upgrades", Until: &until})
	if err != nil {
		t.Fatal(err)
	}
	inc, err := f.st.Incident(ctx, m.IncidentID)
	if err != nil {
		t.Fatalf("maintenance opened no incident: %v", err)
	}
	if inc.Name != MaintenanceIncidentName || inc.Type != api.Planned || inc.Status != api.Degraded || inc.Description != "Kernel upgrades" ||
		inc.End == nil || !inc.End.Equal(until) || len(inc.ResourceIDs) != 2 {
		t.Errorf("incident %+v", inc)
	}
	if e := f.svc.WriteGate(ctx); e == nil || !strings.Contains(e.Detail, "in maintenance: Kernel upgrades") {
		t.Errorf("maintenance gate %+v", e)
	}
	// A new message updates the same incident.
	m2, err := f.svc.SetMode(ctx, api1, ModeInput{Mode: "maintenance", Message: "Kernel upgrades, then a reboot"})
	if err != nil || m2.IncidentID != m.IncidentID {
		t.Fatalf("message change: %+v %v", m2, err)
	}
	inc, _ = f.st.Incident(ctx, m.IncidentID)
	if inc.Description != "Kernel upgrades, then a reboot" || inc.End != nil {
		t.Errorf("updated incident %+v", inc)
	}
	// Read-only from maintenance resolves the incident.
	f.clk.add(time.Hour)
	if _, err := f.svc.SetMode(ctx, api1, ModeInput{Mode: "read-only"}); err != nil {
		t.Fatal(err)
	}
	inc, _ = f.st.Incident(ctx, m.IncidentID)
	if inc.Resolution != api.ResolutionCompleted || inc.Status != api.Up || inc.End == nil || !inc.End.Equal(t0.Add(time.Hour)) {
		t.Errorf("resolved incident %+v", inc)
	}
	evs, _ := f.st.Events(ctx)
	if len(evs) != 4 {
		t.Errorf("%d events, want 2 at the start and 2 at the end", len(evs))
	}
	// Maintenance again opens a new one; normal resolves it.
	m3, _ := f.svc.SetMode(ctx, api1, ModeInput{Mode: "maintenance"})
	if m3.IncidentID == "" || m3.IncidentID == m.IncidentID {
		t.Errorf("second maintenance incident %q", m3.IncidentID)
	}
	if _, err := f.svc.SetMode(ctx, api1, ModeInput{Mode: "normal"}); err != nil {
		t.Fatal(err)
	}
	ins, _ := f.st.Incidents(ctx)
	for _, in := range ins {
		if !in.Finished(f.clk.now()) {
			t.Errorf("incident %s still open after resume", in.ID)
		}
	}
	// One audit event per mode change, naming the incident.
	var modes []string
	for _, e := range f.j.all() {
		if e.Type != AuditMode {
			t.Errorf("a mode change recorded %s", e.Type)
		}
		modes = append(modes, e.Subject+"/"+e.Details["Incident"].(string))
	}
	if len(modes) != 5 || !strings.HasPrefix(modes[0], "maintenance/"+m.IncidentID) || modes[2] != "read-only/" {
		t.Errorf("mode events %q", modes)
	}
}

func TestModePersistsAndIsShared(t *testing.T) {
	db := store.NewMemory()
	a := newFixture(t, db)
	if _, err := a.svc.SetMode(ctx, api1, ModeInput{Mode: "read-only", Message: "upgrade"}); err != nil {
		t.Fatal(err)
	}
	// A server started on the same database (a restart, or another
	// process) loads the mode before it serves.
	b := newFixture(t, db)
	if err := b.svc.Load(ctx); err != nil {
		t.Fatal(err)
	}
	if b.svc.Mode().Mode != store.ModeReadOnly || b.svc.WriteGate(ctx) == nil {
		t.Fatalf("loaded mode %+v", b.svc.Mode())
	}
	// A change made in a refreshes b once b's copy is older than the TTL.
	if _, err := a.svc.SetMode(ctx, api1, ModeInput{Mode: "normal"}); err != nil {
		t.Fatal(err)
	}
	if b.svc.Mode().Mode != store.ModeReadOnly {
		t.Fatal("b reread before its TTL")
	}
	b.clk.add(DefaultModeTTL)
	eventually(t, "b sees the change", func() bool { return b.svc.Mode().Mode == store.ModeNormal })
	if b.svc.WriteGate(ctx) != nil {
		t.Error("b still refuses")
	}
}

func TestUnreadableModeKeepsTheLast(t *testing.T) {
	f := newFixture(t, nil)
	if _, err := f.svc.SetMode(ctx, api1, ModeInput{Mode: "read-only"}); err != nil {
		t.Fatal(err)
	}
	f.db.Fail = errors.New("htcondordb is down")
	f.clk.add(DefaultModeTTL)
	_ = f.svc.State() // starts a refresh, which fails
	eventually(t, "the refresh ends", func() bool {
		f.svc.mu.Lock()
		defer f.svc.mu.Unlock()
		return !f.svc.refreshing
	})
	if f.svc.Mode().Mode != store.ModeReadOnly {
		t.Errorf("a failed read changed the mode to %q", f.svc.Mode().Mode)
	}
}

func TestDenied(t *testing.T) {
	f := newFixture(t, nil)
	f.svc.Denied(ctx, Caller{Surface: SurfaceWeb, User: "alice"}, OpSetMode)
	e := f.j.last(t)
	if e.Type != AuditMode || e.Outcome != audit.OutcomeDenied || e.Reason != "not_admin" || e.Actor != "alice" || e.Details["Via"] != SurfaceWeb || e.Details["Action"] != "set" {
		t.Errorf("denied %+v", e)
	}
}

func TestRegistry(t *testing.T) {
	seen := map[string]bool{}
	for _, o := range Operations {
		if seen[o.Name] || seen[o.ID] || o.Method == "" || !strings.HasPrefix(o.Path, AdminPrefix+"/") || len(o.CLI) == 0 || o.AuditType == "" {
			t.Errorf("operation %+v", o)
		}
		seen[o.Name], seen[o.ID] = true, true
	}
	if len(Operations) != 9 {
		t.Errorf("%d operations", len(Operations))
	}
}

// settle waits for f's background read to end.
func settle(t *testing.T, f *fixture) {
	t.Helper()
	eventually(t, "the background read ends", func() bool {
		f.svc.mu.Lock()
		defer f.svc.mu.Unlock()
		return !f.svc.refreshing
	})
}

// expiries are the audit events of modes reaching their until-time.
func (j *journal) expiries() []audit.AppEvent {
	var out []audit.AppEvent
	for _, e := range j.all() {
		if e.Type == AuditMode && e.Details["Action"] == "expire" {
			out = append(out, e)
		}
	}
	return out
}

// TestExpiry: a mode ends at its until-time. Until then Retry-After counts
// down to it; from then the mode is normal in every reader at once, and
// the first read that finds it stored stores normal, resolves the
// maintenance incident at the until-time and records one event.
func TestExpiry(t *testing.T) {
	f := newFixture(t, nil)
	until := t0.Add(time.Hour)
	m, err := f.svc.SetMode(ctx, api1, ModeInput{Mode: "maintenance", Message: "upgrade", Until: &until})
	if err != nil {
		t.Fatal(err)
	}
	if e := f.svc.WriteGate(ctx); e == nil || e.Header.Get("Retry-After") != "3600" {
		t.Fatalf("gate: %+v", e)
	}
	f.clk.add(time.Hour - time.Second)
	if e := f.svc.WriteGate(ctx); e == nil || e.Header.Get("Retry-After") != "1" {
		t.Fatalf("gate a second before: %+v", e)
	}
	f.clk.add(time.Second)
	// The copy this process holds applies the until-time itself.
	if e := f.svc.WriteGate(ctx); e != nil {
		t.Errorf("gate at the until-time: %+v", e)
	}
	if v := f.svc.View(f.svc.State()); v.Mode != "normal" || v.Since == nil || !v.Since.Equal(until) {
		t.Errorf("view at the until-time: %+v", v)
	}
	// Stored by the next read (the gate above started one in the
	// background).
	if err := f.svc.Load(ctx); err != nil {
		t.Fatal(err)
	}
	settle(t, f)
	st, _ := f.st.ServiceState(ctx)
	if st.Mode.Mode != store.ModeNormal || st.Mode.SetBy != ExpiredBy || !st.Mode.Since.Equal(until) {
		t.Errorf("stored %+v", st.Mode)
	}
	inc, _ := f.st.Incident(ctx, m.IncidentID)
	if inc.Resolution != "completed" || inc.Status != "up" || inc.End == nil || !inc.End.Equal(until) {
		t.Errorf("maintenance incident %+v", inc)
	}
	exp := f.j.expiries()
	if len(exp) != 1 || exp[0].Details["Via"] != SurfaceSystem || exp[0].Details["Previous"] != "maintenance" ||
		exp[0].Details["Incident"] != m.IncidentID || exp[0].Outcome != audit.OutcomeSuccess || exp[0].Subject != "normal" {
		t.Errorf("expiry events %+v", exp)
	}
	// Reading again changes nothing more.
	if err := f.svc.Load(ctx); err != nil {
		t.Fatal(err)
	}
	if n := len(f.j.expiries()); n != 1 {
		t.Errorf("%d expiry events after a second read", n)
	}
}

// TestExpiryTwoProcesses: two services over one store both apply the
// until-time, and exactly one stores it, resolves the incident and
// records the event.
func TestExpiryTwoProcesses(t *testing.T) {
	for round := range 20 {
		db := store.NewMemory()
		a, b := newFixture(t, db), newFixture(t, db)
		until := t0.Add(10 * time.Minute)
		m, err := a.svc.SetMode(ctx, api1, ModeInput{Mode: "maintenance", Until: &until})
		if err != nil {
			t.Fatal(err)
		}
		if err := b.svc.Load(ctx); err != nil || b.svc.WriteGate(ctx) == nil {
			t.Fatalf("b does not refuse: %v", err)
		}
		a.clk.add(10 * time.Minute)
		b.clk.add(10 * time.Minute)
		if a.svc.WriteGate(ctx) != nil || b.svc.WriteGate(ctx) != nil {
			t.Fatal("a process refuses past the until-time")
		}
		var wg sync.WaitGroup
		for _, f := range []*fixture{a, b} {
			wg.Go(func() {
				if err := f.svc.Load(ctx); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		// The reads past the until-time also started background ones.
		settle(t, a)
		settle(t, b)
		if n := len(a.j.expiries()) + len(b.j.expiries()); n != 1 {
			t.Fatalf("round %d: %d expiry events, want 1", round, n)
		}
		evs, _ := a.st.Events(ctx)
		resolved := 0
		for _, ev := range evs {
			if ev.IncidentID == m.IncidentID && strings.HasPrefix(ev.Description, "Incident resolved") {
				resolved++
			}
		}
		if resolved != 2 {
			t.Fatalf("round %d: %d resolution events, want one per resource (2)", round, resolved)
		}
	}
}

// TestSetModeAfterExpiry: a change made after the until-time and before
// any read stored it replaces normal, not the expired mode.
func TestSetModeAfterExpiry(t *testing.T) {
	f := newFixture(t, nil)
	until := t0.Add(time.Minute)
	m, _ := f.svc.SetMode(ctx, api1, ModeInput{Mode: "maintenance", Until: &until})
	f.clk.add(time.Hour)
	m2, err := f.svc.SetMode(ctx, cli, ModeInput{Mode: "maintenance", Message: "again"})
	if err != nil {
		t.Fatal(err)
	}
	if m2.IncidentID == "" || m2.IncidentID == m.IncidentID {
		t.Errorf("the new maintenance reused incident %q", m2.IncidentID)
	}
	old, _ := f.st.Incident(ctx, m.IncidentID)
	if old.Resolution != "completed" || !old.End.Equal(until) {
		t.Errorf("expired incident %+v", old)
	}
	last := f.j.last(t)
	if len(f.j.expiries()) != 1 || last.Details["Action"] != "set" || last.Details["Previous"] != "normal" {
		t.Errorf("events: %d expiries, last %+v", len(f.j.expiries()), last)
	}
}

// slowRead is a store whose next read of the service table, once armed,
// answers what the table held when it was asked, but only after release
// is closed.
type slowRead struct {
	*store.Memory
	mu      sync.Mutex
	armed   bool
	entered chan struct{}
	release chan struct{}
}

func (d *slowRead) arm() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.armed, d.entered, d.release = true, make(chan struct{}), make(chan struct{})
}

func (d *slowRead) Query(c context.Context, table, constraint string, limit int) ([]string, error) {
	rows, err := d.Memory.Query(c, table, constraint, limit)
	d.mu.Lock()
	hold := d.armed && table == store.ServiceTable
	if hold {
		d.armed = false
	}
	entered, release := d.entered, d.release
	d.mu.Unlock()
	if hold {
		close(entered)
		<-release
	}
	return rows, err
}

// TestRefreshDoesNotUndoALocalChange: a background read that began
// before this process changed the mode does not put the older mode back.
func TestRefreshDoesNotUndoALocalChange(t *testing.T) {
	db := &slowRead{Memory: store.NewMemory()}
	f := newFixtureOn(t, db)
	if err := f.svc.Load(ctx); err != nil {
		t.Fatal(err)
	}
	f.clk.add(DefaultModeTTL)
	db.arm()
	_ = f.svc.State() // starts a background read, held after it has read "normal"
	<-db.entered
	if _, err := f.svc.SetMode(ctx, api1, ModeInput{Mode: "read-only"}); err != nil {
		t.Fatal(err)
	}
	close(db.release)
	settle(t, f)
	if m := f.svc.Mode(); m.Mode != store.ModeReadOnly {
		t.Errorf("the older read replaced the change: mode %q", m.Mode)
	}
	if f.svc.WriteGate(ctx) == nil {
		t.Error("the gate lets changes through")
	}
}

// faulty is a store whose reads or writes of chosen tables fail, and
// which runs after once, after the first read of the service table.
type faulty struct {
	*store.Memory
	mu         sync.Mutex
	readFails  map[string]bool
	writeFails map[string]bool
	after      func()
}

func (d *faulty) fail(read bool, table string, on bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	m := &d.writeFails
	if read {
		m = &d.readFails
	}
	if *m == nil {
		*m = map[string]bool{}
	}
	(*m)[table] = on
}

func (d *faulty) Query(c context.Context, table, constraint string, limit int) ([]string, error) {
	d.mu.Lock()
	bad, after := d.readFails[table], d.after
	if table == store.ServiceTable {
		d.after = nil
	}
	d.mu.Unlock()
	if bad {
		return nil, errors.New("htcondordb is down")
	}
	rows, err := d.Memory.Query(c, table, constraint, limit)
	if after != nil && table == store.ServiceTable {
		after()
	}
	return rows, err
}

func (d *faulty) Put(c context.Context, table string, ads map[string]string) error {
	d.mu.Lock()
	bad := d.writeFails[table]
	d.mu.Unlock()
	if bad {
		return errors.New("htcondordb is down")
	}
	return d.Memory.Put(c, table, ads)
}

// TestMaintenanceBookkeeping: the maintenance incident is never left
// inconsistent with the mode without saying so.
func TestMaintenanceBookkeeping(t *testing.T) {
	db := &faulty{Memory: store.NewMemory()}
	f := newFixtureOn(t, db)
	m, err := f.svc.SetMode(ctx, api1, ModeInput{Mode: "maintenance", Message: "one"})
	if err != nil {
		t.Fatal(err)
	}

	// An incident that cannot be read stops a change, before anything is
	// written: staying in maintenance, and leaving it.
	db.fail(true, store.IncidentsTable, true)
	for _, in := range []ModeInput{{Mode: "maintenance", Message: "two"}, {Mode: "normal"}} {
		_, err := f.svc.SetMode(ctx, api1, in)
		checkProblem(t, err, http.StatusServiceUnavailable, "")
		if st, _ := f.st.ServiceState(ctx); st.Mode.Mode != "maintenance" || st.Mode.Message != "one" || st.Mode.IncidentID != m.IncidentID {
			t.Errorf("%s with the incident unreadable changed the mode to %+v", in.Mode, st.Mode)
		}
	}
	db.fail(true, store.IncidentsTable, false)
	if ins, _ := f.st.Incidents(ctx); len(ins) != 1 {
		t.Errorf("%d incidents after refused changes, want 1", len(ins))
	}

	// The incident written after the mode fails: the mode stands and the
	// answer says the incident was not stored.
	db.fail(false, store.IncidentsTable, true)
	_, err = f.svc.SetMode(ctx, api1, ModeInput{Mode: "normal"})
	checkProblem(t, err, http.StatusServiceUnavailable, "")
	if !strings.Contains(err.Error(), "is now normal") {
		t.Errorf("error %v", err)
	}
	if e := f.j.last(t); e.Outcome != audit.OutcomeFailure || e.Reason != "incident_not_stored" {
		t.Errorf("audit %+v", e)
	}
	if st, _ := f.st.ServiceState(ctx); st.Mode.Mode != "normal" {
		t.Errorf("mode %+v", st.Mode)
	}
	db.fail(false, store.IncidentsTable, false)

	// An incident gone from the table: leaving needs nothing; entering
	// again opens a new one.
	m2, err := f.svc.SetMode(ctx, api1, ModeInput{Mode: "maintenance"})
	if err != nil || m2.IncidentID == "" {
		t.Fatalf("maintenance again: %+v %v", m2, err)
	}
	if err := db.Write(ctx, store.IncidentsTable, nil, []string{m2.IncidentID}); err != nil {
		t.Fatal(err)
	}
	m3, err := f.svc.SetMode(ctx, api1, ModeInput{Mode: "maintenance", Message: "renamed"})
	if err != nil || m3.IncidentID == "" || m3.IncidentID == m2.IncidentID {
		t.Errorf("maintenance with its incident gone: %+v %v", m3, err)
	}
	if _, err := f.st.Incident(ctx, m3.IncidentID); err != nil {
		t.Errorf("the new incident: %v", err)
	}
	if err := db.Write(ctx, store.IncidentsTable, nil, []string{m3.IncidentID}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.SetMode(ctx, api1, ModeInput{Mode: "normal"}); err != nil {
		t.Errorf("leaving with the incident gone: %v", err)
	}
}

// TestSetModeConflict: a mode another process stored after this one read
// it is not overwritten: 409.
func TestSetModeConflict(t *testing.T) {
	db := &faulty{Memory: store.NewMemory()}
	f := newFixtureOn(t, db)
	other := store.New(db.Memory)
	db.after = func() {
		if err := other.PutMode(ctx, store.Mode{Mode: store.ModeReadOnly, Message: "from elsewhere", Since: t0, SetBy: "other"}); err != nil {
			t.Error(err)
		}
	}
	_, err := f.svc.SetMode(ctx, api1, ModeInput{Mode: "maintenance"})
	checkProblem(t, err, http.StatusConflict, "")
	st, _ := f.st.ServiceState(ctx)
	if st.Mode.Message != "from elsewhere" {
		t.Errorf("the other process's mode was overwritten: %+v", st.Mode)
	}
	if ins, _ := f.st.Incidents(ctx); len(ins) != 0 {
		t.Errorf("a refused change opened %d incidents", len(ins))
	}
}

// TestSetModeSerialized: concurrent changes in one process each apply in
// turn, and leave at most one open maintenance incident.
func TestSetModeSerialized(t *testing.T) {
	f := newFixture(t, nil)
	var wg sync.WaitGroup
	errs := make(chan error, 40)
	for i := range 40 {
		mode := []string{"maintenance", "read-only", "normal", "maintenance"}[i%4]
		wg.Go(func() {
			if _, err := f.svc.SetMode(ctx, api1, ModeInput{Mode: mode}); err != nil {
				errs <- err
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent change: %v", err)
	}
	st, _ := f.st.ServiceState(ctx)
	ins, _ := f.st.Incidents(ctx)
	open := 0
	for _, in := range ins {
		if !in.Finished(f.clk.now()) {
			open++
			if st.Mode.Mode != "maintenance" || in.ID != st.Mode.IncidentID {
				t.Errorf("open incident %s with mode %+v", in.ID, st.Mode)
			}
		}
	}
	if open > 1 {
		t.Errorf("%d open maintenance incidents", open)
	}
}
