package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/bbockelm/htcondor-iri/api"
)

var t0 = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

func incident(id string, start time.Time) Incident {
	return Incident{
		ID: id, Name: "Maintenance", Description: `A "quoted" \ description`,
		Status: api.Down, Type: api.Planned, Resolution: api.ResolutionPending,
		Start: start, LastModified: start, ResourceIDs: []string{"r1", "r2"},
	}
}

func TestIncidentRoundTrip(t *testing.T) {
	ctx := context.Background()
	s := New(NewMemory())
	end := t0.Add(2 * time.Hour)
	in := incident("i1", t0)
	in.End = &end
	if err := s.PutIncident(ctx, in); err != nil {
		t.Fatal(err)
	}
	if err := s.PutIncident(ctx, incident("i2", t0.Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	got, err := s.Incident(ctx, "i1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != in.Name || got.Description != in.Description || got.Status != in.Status || got.Type != in.Type ||
		got.Resolution != in.Resolution || !got.Start.Equal(in.Start) || got.End == nil || !got.End.Equal(end) ||
		strings.Join(got.ResourceIDs, ",") != "r1,r2" {
		t.Errorf("round trip: got %+v want %+v", got, in)
	}
	list, err := s.Incidents(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].ID != "i2" || list[1].ID != "i1" {
		t.Errorf("incidents not newest first: %+v", list)
	}
	if list[0].End != nil {
		t.Errorf("open-ended incident has an end: %v", list[0].End)
	}

	// A put replaces.
	in.Resolution = api.ResolutionCompleted
	if err := s.PutIncident(ctx, in); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Incident(ctx, "i1"); got.Resolution != api.ResolutionCompleted {
		t.Errorf("replace: resolution %q", got.Resolution)
	}
	if list, _ := s.Incidents(ctx); len(list) != 2 {
		t.Errorf("replace added a row: %d", len(list))
	}

	if _, err := s.Incident(ctx, `no"such`); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing incident: %v", err)
	}
}

func TestEventRoundTrip(t *testing.T) {
	ctx := context.Background()
	s := New(NewMemory())
	evs := []Event{
		{ID: "e1", Name: "n", Status: api.Down, OccurredAt: t0, LastModified: t0, ResourceID: "r1", IncidentID: "i1"},
		{ID: "e2", Status: api.Up, OccurredAt: t0.Add(time.Minute), ResourceID: "r1"},
	}
	if err := s.PutEvents(ctx, evs...); err != nil {
		t.Fatal(err)
	}
	list, err := s.Events(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].ID != "e2" || list[1].ID != "e1" {
		t.Fatalf("events not newest first: %+v", list)
	}
	if list[1].IncidentID != "i1" || list[0].IncidentID != "" || list[1].Name != "n" {
		t.Errorf("fields: %+v", list)
	}
	// LastModified defaults to the time the event occurred.
	if !list[0].LastModified.Equal(t0.Add(time.Minute)) {
		t.Errorf("last modified: %v", list[0].LastModified)
	}
	if got, err := s.Event(ctx, "e1"); err != nil || got.ResourceID != "r1" {
		t.Errorf("event e1: %+v %v", got, err)
	}
	if _, err := s.Event(ctx, "e3"); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing event: %v", err)
	}
	if err := s.PutEvents(ctx); err != nil {
		t.Errorf("no events: %v", err)
	}
}

func TestValidation(t *testing.T) {
	ctx := context.Background()
	s := New(NewMemory())
	bad := []Incident{
		{},
		func() Incident { in := incident("x", t0); in.Status = "broken"; return in }(),
		func() Incident { in := incident("x", t0); in.Type = "surprise"; return in }(),
		func() Incident { in := incident("x", t0); in.Resolution = "maybe"; return in }(),
		func() Incident { in := incident("x", time.Time{}); return in }(),
		func() Incident { e := t0.Add(-time.Hour); in := incident("x", t0); in.End = &e; return in }(),
		func() Incident { in := incident("x", t0); in.ResourceIDs = []string{"a,b"}; return in }(),
	}
	for i, in := range bad {
		if err := s.PutIncident(ctx, in); err == nil {
			t.Errorf("bad incident %d accepted", i)
		}
	}
	badEv := []Event{
		{},
		{ID: "e", Status: "x", OccurredAt: t0, ResourceID: "r"},
		{ID: "e", Status: api.Up, OccurredAt: t0},
		{ID: "e", Status: api.Up, ResourceID: "r"},
	}
	for i, ev := range badEv {
		if err := s.PutEvents(ctx, ev); err == nil {
			t.Errorf("bad event %d accepted", i)
		}
	}
	if list, _ := s.Incidents(ctx); len(list) != 0 {
		t.Errorf("a refused incident was stored: %+v", list)
	}
}

func TestFinished(t *testing.T) {
	end := t0.Add(time.Hour)
	cases := []struct {
		name string
		in   Incident
		at   time.Time
		want bool
	}{
		{"open-ended", Incident{Resolution: api.ResolutionUnresolved}, t0, false},
		{"before end", Incident{End: &end, Resolution: api.ResolutionPending}, t0, false},
		{"at end", Incident{End: &end, Resolution: api.ResolutionPending}, end, true},
		{"completed", Incident{Resolution: api.ResolutionCompleted}, t0, true},
		{"cancelled", Incident{Resolution: api.ResolutionCancelled}, t0, true},
		{"extended", Incident{Resolution: api.ResolutionExtended}, t0, false},
	}
	for _, c := range cases {
		if got := c.in.Finished(c.at); got != c.want {
			t.Errorf("%s: Finished = %v", c.name, got)
		}
	}
}

func TestReadErrors(t *testing.T) {
	ctx := context.Background()
	db := NewMemory()
	s := New(db)
	if err := db.Put(ctx, IncidentsTable, map[string]string{"k": `Name = "no id"`}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Incidents(ctx); err == nil {
		t.Error("an incident ad without Id was accepted")
	}
	db.Fail = errors.New("htcondordb down")
	if _, err := s.Events(ctx); err == nil || !strings.Contains(err.Error(), "htcondordb down") {
		t.Errorf("read failure: %v", err)
	}
	if err := s.PutEvents(ctx, Event{ID: "e", Status: api.Up, OccurredAt: t0, ResourceID: "r"}); err == nil {
		t.Error("write failure not reported")
	}
}

func TestMemoryZeroValue(t *testing.T) {
	var m Memory
	if err := m.Put(context.Background(), "t", map[string]string{"k": `A = 1`}); err != nil {
		t.Fatal(err)
	}
	rows, err := m.Query(context.Background(), "t", "A == 1", 0)
	if err != nil || len(rows) != 1 {
		t.Errorf("rows %v err %v", rows, err)
	}
}

func TestNewSyntaxRows(t *testing.T) {
	// htcondordb answers table reads in new ClassAd syntax.
	ctx := context.Background()
	db := NewMemory()
	row := `[Id = "e9"; Status = "down"; OccurredAt = 1797047960; ResourceId = "r1"; Name = "n"]`
	if err := db.Put(ctx, EventsTable, map[string]string{"e9": row}); err != nil {
		t.Fatal(err)
	}
	ev, err := New(db).Event(ctx, "e9")
	if err != nil || ev.Status != api.Down || ev.OccurredAt.Unix() != 1797047960 {
		t.Errorf("new-syntax row: %+v %v", ev, err)
	}
}

func TestServiceStateRoundTrip(t *testing.T) {
	ctx := context.Background()
	db := NewMemory()
	s := New(db)
	st, err := s.ServiceState(ctx)
	if err != nil || st.Mode.Mode != ModeNormal || len(st.Overrides) != 0 {
		t.Fatalf("empty table: %+v %v", st, err)
	}
	until := t0.Add(time.Hour)
	m := Mode{Mode: ModeMaintenance, Message: `"quoted" \ message`, Until: &until, Since: t0, SetBy: "root (sudo by ops)", IncidentID: "inc-1"}
	if err := s.PutMode(ctx, m); err != nil {
		t.Fatal(err)
	}
	if err := s.PutMode(ctx, Mode{Mode: "off"}); err == nil {
		t.Error("an unknown mode was stored")
	}
	for _, o := range []Override{
		{ResourceID: "r2", Status: api.Down, Reason: "drained", Since: t0, SetBy: "ops"},
		{ResourceID: "r1", Status: api.Up, Since: t0},
	} {
		if err := s.PutOverride(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.PutOverride(ctx, Override{ResourceID: "r3", Status: "sideways"}); err == nil {
		t.Error("an override with an unknown status was stored")
	}
	st, err = s.ServiceState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode.Mode != m.Mode || st.Mode.Message != m.Message || st.Mode.Until == nil || !st.Mode.Until.Equal(until) ||
		!st.Mode.Since.Equal(t0) || st.Mode.SetBy != m.SetBy || st.Mode.IncidentID != "inc-1" {
		t.Errorf("mode round trip: %+v", st.Mode)
	}
	if len(st.Overrides) != 2 || st.Overrides[0].ResourceID != "r1" || st.Overrides[1].Reason != "drained" || st.Overrides[1].Status != api.Down {
		t.Errorf("overrides %+v", st.Overrides)
	}
	if err := s.DeleteOverride(ctx, "r2"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteOverride(ctx, "r2"); err != nil {
		t.Errorf("deleting an absent override: %v", err)
	}
	if st, _ := s.ServiceState(ctx); len(st.Overrides) != 1 {
		t.Errorf("after delete: %+v", st.Overrides)
	}
	// A mode this version does not know refuses changes.
	if err := db.Put(ctx, ServiceTable, map[string]string{"mode": "MyType = \"IriServiceMode\"\nMode = \"frozen\"\nSince = 1\n"}); err != nil {
		t.Fatal(err)
	}
	if st, _ := s.ServiceState(ctx); st.Mode.Mode != ModeReadOnly {
		t.Errorf("an unknown stored mode reads as %q", st.Mode.Mode)
	}
}

// TestTextRoundTrip: line breaks and other control characters in stored
// text become spaces; nothing else about the ad changes.
func TestTextRoundTrip(t *testing.T) {
	ctx := context.Background()
	s := New(NewMemory())
	text := "line one\nline two\r\n\ttabbed \"quoted\" \\ Mode = \"normal\""
	want := "line one line two   tabbed \"quoted\" \\ Mode = \"normal\""
	in := incident("i1", t0)
	in.Name, in.Description = text, text
	if err := s.PutIncident(ctx, in); err != nil {
		t.Fatal(err)
	}
	if err := s.PutEvents(ctx, Event{ID: "e1", Name: text, Description: text, Status: api.Up, OccurredAt: t0, ResourceID: "r1"}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutMode(ctx, Mode{Mode: ModeReadOnly, Message: text, Since: t0, SetBy: "ops"}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutOverride(ctx, Override{ResourceID: "r1", Status: api.Down, Reason: text, Since: t0}); err != nil {
		t.Fatal(err)
	}
	gi, _ := s.Incident(ctx, "i1")
	ge, _ := s.Event(ctx, "e1")
	st, err := s.ServiceState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for name, got := range map[string]string{
		"incident name": gi.Name, "incident description": gi.Description, "event name": ge.Name, "event description": ge.Description,
		"mode message": st.Mode.Message, "override reason": st.Overrides[0].Reason,
	} {
		if got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	if st.Mode.Mode != ModeReadOnly || gi.Status != api.Down {
		t.Errorf("text changed other attributes: mode %q, status %q", st.Mode.Mode, gi.Status)
	}
}
