package main

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/htcondor/golang-htcondor/audit"

	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/internal/daemoncmd"
	"github.com/bbockelm/htcondor-iri/internal/iriaudit"
	"github.com/bbockelm/htcondor-iri/store"
)

// memoryStore points the incident and event subcommands at an in-memory
// table store for the test, and returns it.
func memoryStore(t *testing.T) *store.Store {
	t.Helper()
	t.Setenv("CONDOR_CONFIG", "ONLY_ENV")
	t.Setenv("_CONDOR_IRI_STATE_DIR", t.TempDir()) // ids.json
	st := store.New(store.NewMemory())
	old := openStore
	openStore = func(*config.Config) (*store.Store, error) { return st, nil }
	t.Cleanup(func() { openStore = old })
	reports(t)
	return st
}

// reports collects the events the commands report to the server.
func reports(t *testing.T) *[]daemoncmd.Event {
	t.Helper()
	var got []daemoncmd.Event
	old := reportEvent
	reportEvent = func(_ *config.Config, e daemoncmd.Event) error {
		// What report sends: the outcome filled in.
		if e.Outcome == "" {
			e.Outcome = audit.OutcomeSuccess
		}
		if err := daemoncmd.Validate(e); err != nil {
			t.Errorf("the server would refuse %+v: %v", e, err)
		}
		got = append(got, e)
		return nil
	}
	t.Cleanup(func() { reportEvent = old })
	return &got
}

func exampleConfig(t *testing.T) string {
	t.Helper()
	path, err := filepath.Abs("../../examples/ap-colocated.conf")
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func TestIncidentLifecycle(t *testing.T) {
	st := memoryStore(t)
	reported := reports(t)
	conf := exampleConfig(t)
	ctx := context.Background()

	code, out, errs := runCmd("incident", "open", "-config", conf, "-name", "Storage outage",
		"-description", "NFS server down", "-resource", "staging", "-resource", "pool", "-resource", "staging")
	if code != 0 {
		t.Fatalf("open: %d %s", code, errs)
	}
	id := strings.TrimSpace(out)
	in, err := st.Incident(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if in.Status != "down" || in.Type != "unplanned" || in.Resolution != "unresolved" || in.End != nil ||
		strings.Join(in.ResourceIDs, " ") != "992240f4-9953-50f9-a967-914dda8da43d 376d8b97-be9d-50d5-af5b-66b1946b4f3e" {
		t.Errorf("opened %+v", in)
	}
	evs, _ := st.Events(ctx)
	if len(evs) != 2 {
		t.Fatalf("open wrote %d events, want one per resource", len(evs))
	}

	// A planned incident starting later is pending.
	code, out, errs = runCmd("incident", "open", "-config", conf, "-name", "Maintenance", "-type", "planned",
		"-start", "+24h", "-end", "+30h", "-resource", "home")
	if code != 0 {
		t.Fatalf("open planned: %d %s", code, errs)
	}
	planned, _ := st.Incident(ctx, strings.TrimSpace(out))
	if planned.Resolution != "pending" || planned.End == nil || planned.End.Sub(planned.Start).Hours() != 6 {
		t.Errorf("planned %+v", planned)
	}

	// update: ID before or after the flags; a status change adds events.
	if code, _, errs = runCmd("incident", "update", id, "-config", conf, "-status", "degraded", "-end", "+2h"); code != 0 {
		t.Fatalf("update: %d %s", code, errs)
	}
	in, _ = st.Incident(ctx, id)
	evs, _ = st.Events(ctx)
	if in.Status != "degraded" || in.End == nil || len(evs) != 5 {
		t.Errorf("updated %+v, %d events", in, len(evs))
	}
	if code, _, errs = runCmd("incident", "update", "-config", conf, "-end", "none", "-name", "Renamed", id); code != 0 {
		t.Fatalf("update 2: %d %s", code, errs)
	}
	in, _ = st.Incident(ctx, id)
	evs, _ = st.Events(ctx)
	if in.Name != "Renamed" || in.End != nil || len(evs) != 5 {
		t.Errorf("updated %+v, %d events (no status change: no new events)", in, len(evs))
	}

	code, out, _ = runCmd("incident", "list", "-config", conf)
	if code != 0 || !strings.Contains(out, id) || !strings.Contains(out, "staging,pool") || strings.Count(out, "\n") != 3 {
		t.Errorf("list: %d\n%s", code, out)
	}

	if code, _, errs = runCmd("incident", "resolve", id, "-config", conf); code != 0 {
		t.Fatalf("resolve: %d %s", code, errs)
	}
	in, _ = st.Incident(ctx, id)
	evs, _ = st.Events(ctx)
	if in.Resolution != "completed" || in.Status != "up" || in.End == nil || len(evs) != 7 {
		t.Errorf("resolved %+v, %d events", in, len(evs))
	}
	var actions []string
	for _, e := range *reported {
		if e.Type != iriaudit.Incident || e.Outcome != audit.OutcomeSuccess {
			t.Errorf("reported %+v", e)
		}
		if e.Subject == id {
			actions = append(actions, e.Details["Action"].(string))
		}
	}
	if len(*reported) != 5 || strings.Join(actions, " ") != "open update update resolve" {
		t.Errorf("reported %d events, actions on %s: %q", len(*reported), id, actions)
	}

	// A finished incident leaves the default list, but not -all.
	_, out, _ = runCmd("incident", "list", "-config", conf)
	if strings.Contains(out, id) {
		t.Errorf("finished incident listed:\n%s", out)
	}
	code, out, _ = runCmd("incident", "list", "-config", conf, "-all", "-json")
	var all []store.Incident
	if err := json.Unmarshal([]byte(out), &all); code != 0 || err != nil || len(all) != 2 {
		t.Errorf("list -all -json: %d %v %d", code, err, len(all))
	}
}

func TestEventAddList(t *testing.T) {
	st := memoryStore(t)
	reported := reports(t)
	conf := exampleConfig(t)
	ctx := context.Background()

	_, out, _ := runCmd("incident", "open", "-config", conf, "-name", "Slow", "-status", "degraded", "-resource", "home")
	inc := strings.TrimSpace(out)

	code, out, errs := runCmd("event", "add", "-config", conf, "-resource", "pool", "-status", "down", "-at", "-5m",
		"-description", "schedd restarted")
	if code != 0 {
		t.Fatalf("add: %d %s", code, errs)
	}
	lone, err := st.Event(ctx, strings.TrimSpace(out))
	if err != nil || lone.IncidentID != "" || lone.Status != "down" || lone.ResourceID != "376d8b97-be9d-50d5-af5b-66b1946b4f3e" {
		t.Errorf("event %+v %v", lone, err)
	}
	code, out, errs = runCmd("event", "add", "-config", conf, "-resource", "home", "-status", "up", "-incident", inc)
	if code != 0 {
		t.Fatalf("add to incident: %d %s", code, errs)
	}
	ev, _ := st.Event(ctx, strings.TrimSpace(out))
	if ev.Name != "Slow" || ev.IncidentID != inc {
		t.Errorf("event in incident %+v", ev)
	}
	if r := *reported; len(r) != 3 || r[2].Type != iriaudit.StatusEvent || r[2].Subject != ev.ID || r[2].Details["Incident"] != inc {
		t.Errorf("reported %+v", r)
	}

	_, out, _ = runCmd("event", "list", "-config", conf)
	if n := strings.Count(out, "\n"); n != 4 {
		t.Errorf("list: %d lines, want header + 3\n%s", n, out)
	}
	code, out, _ = runCmd("event", "list", "-config", conf, "-incident", inc, "-json")
	var evs []store.Event
	if err := json.Unmarshal([]byte(out), &evs); code != 0 || err != nil || len(evs) != 2 {
		t.Errorf("list -incident: %d %v %d", code, err, len(evs))
	}
	code, out, _ = runCmd("event", "list", "-config", conf, "-resource", "pool", "-json")
	evs = nil
	if err := json.Unmarshal([]byte(out), &evs); code != 0 || err != nil || len(evs) != 1 || evs[0].ID != lone.ID {
		t.Errorf("list -resource: %d %v %+v", code, err, evs)
	}
}

func TestIncidentErrors(t *testing.T) {
	st := memoryStore(t)
	conf := exampleConfig(t)
	for _, c := range []struct {
		args []string
		code int
		msg  string
	}{
		{[]string{"incident"}, 2, "usage"},
		{[]string{"incident", "close"}, 2, "usage"},
		{[]string{"incident", "open", "-config", conf, "-resource", "pool"}, 2, "-name"},
		{[]string{"incident", "open", "-config", conf, "-name", "x"}, 2, "-resource"},
		{[]string{"incident", "open", "-config", conf, "-name", "x", "-resource", "nope"}, 1, `no resource "nope"`},
		{[]string{"incident", "open", "-config", conf, "-name", "x", "-resource", "pool", "-status", "sideways"}, 1, "status"},
		{[]string{"incident", "open", "-config", conf, "-name", "x", "-resource", "pool", "-start", "yesterday"}, 1, "yesterday"},
		{[]string{"incident", "update", "-config", conf}, 2, "usage"},
		{[]string{"incident", "update", "-config", conf, "missing", "-status", "up"}, 1, "not found"},
		{[]string{"incident", "resolve", "-config", conf, "missing"}, 1, "not found"},
		{[]string{"event"}, 2, "usage"},
		{[]string{"event", "add", "-config", conf, "-resource", "pool"}, 2, "-status"},
		{[]string{"event", "add", "-config", conf, "-resource", "pool", "-status", "up", "-incident", "missing"}, 1, "not found"},
	} {
		code, _, errs := runCmd(c.args...)
		if code != c.code || !strings.Contains(errs, c.msg) {
			t.Errorf("%v: %d %q, want %d and %q", c.args, code, errs, c.code, c.msg)
		}
	}
	// update refuses to close an incident; resolve does that.
	_, out, _ := runCmd("incident", "open", "-config", conf, "-name", "x", "-resource", "pool")
	id := strings.TrimSpace(out)
	if code, _, errs := runCmd("incident", "update", id, "-config", conf, "-resolution", "completed"); code != 1 || !strings.Contains(errs, "use resolve") {
		t.Errorf("update -resolution completed: %d %q", code, errs)
	}
	list, _ := st.Incidents(context.Background())
	evs, _ := st.Events(context.Background())
	if len(list) != 1 || len(evs) != 1 {
		t.Errorf("failed commands wrote: %d incidents, %d events", len(list), len(evs))
	}
}

func TestReorder(t *testing.T) {
	got := strings.Join(reorder([]string{"ID", "-status", "up", "-all", "-end=now", "X"}), " ")
	if got != "-status up -all -end=now ID X" {
		t.Errorf("reorder = %q", got)
	}
}
