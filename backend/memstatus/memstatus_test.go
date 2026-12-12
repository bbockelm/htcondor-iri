package memstatus

import (
	"context"
	"testing"
	"time"

	"github.com/bbockelm/htcondor-iri/api"
	"github.com/bbockelm/htcondor-iri/iri"
)

func TestStore(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	s := New()
	s.PutIncident(iri.Incident{
		Incident:    api.Incident{Id: "i1", Status: api.Down, Type: api.Unplanned, Resolution: api.ResolutionUnresolved, Start: t0, LastModified: t0},
		ResourceIDs: []string{"r1"},
	})
	s.PutEvent(iri.Event{Event: api.Event{Id: "e1", Status: api.Down, OccurredAt: t0, LastModified: t0}, ResourceID: "r1", IncidentID: "i1"})
	s.PutEvent(iri.Event{Event: api.Event{Id: "e2", Status: api.Degraded, OccurredAt: t0.Add(time.Hour), LastModified: t0}, ResourceID: "r1", IncidentID: "i1"})
	s.PutEvent(iri.Event{Event: api.Event{Id: "e3", Status: api.Up, OccurredAt: t0, LastModified: t0}, ResourceID: "r2"})

	in, err := s.Incident(ctx, "i1")
	if err != nil {
		t.Fatal(err)
	}
	if len(in.EventIDs) != 2 {
		t.Errorf("incident events %v", in.EventIDs)
	}
	if _, err := s.Incident(ctx, "nope"); err == nil {
		t.Error("unknown incident found")
	}
	evs, _ := s.Events(ctx, api.GetEventsByIncidentParams{IncidentId: ptr("i1")})
	if len(evs) != 2 || evs[0].Event.Id != "e2" {
		t.Errorf("events newest first: %+v", evs)
	}
	st, _ := s.ResourceStatus(ctx, []string{"r1", "r2", "r3"})
	if st["r1"] != api.Degraded || st["r2"] != api.Up {
		t.Errorf("status from latest event: %v", st)
	}
	if _, ok := st["r3"]; ok {
		t.Error("resource without events has a status")
	}
	s.SetResourceStatus("r1", api.Up)
	st, _ = s.ResourceStatus(ctx, []string{"r1"})
	if st["r1"] != api.Up {
		t.Errorf("explicit status: %v", st)
	}
	list, _ := s.Incidents(ctx, api.GetIncidentsParams{Type: ptr(api.Planned)})
	if len(list) != 0 {
		t.Errorf("type filter: %v", list)
	}
	var zero Store
	if l, err := zero.Incidents(ctx, api.GetIncidentsParams{}); err != nil || l == nil || len(l) != 0 {
		t.Errorf("zero store: %v %v", l, err)
	}
}

func ptr[T any](v T) *T { return &v }
