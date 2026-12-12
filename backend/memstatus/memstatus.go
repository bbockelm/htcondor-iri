// Package memstatus is an in-memory iri.Status: incidents and events held
// in the process, lost on restart. It stands in until the htcondordb-backed
// store exists, and serves tests.
package memstatus

import (
	"context"
	"sort"
	"sync"

	"github.com/bbockelm/htcondor-iri/api"
	"github.com/bbockelm/htcondor-iri/iri"
)

// Store is safe for concurrent use. The zero value is empty and ready.
type Store struct {
	mu        sync.RWMutex
	incidents map[string]iri.Incident
	events    map[string]iri.Event
	status    map[string]api.Status
}

var _ iri.Status = (*Store)(nil)

// New returns an empty store.
func New() *Store { return &Store{} }

func (s *Store) init() {
	if s.incidents == nil {
		s.incidents = map[string]iri.Incident{}
		s.events = map[string]iri.Event{}
		s.status = map[string]api.Status{}
	}
}

// PutIncident adds or replaces an incident.
func (s *Store) PutIncident(in iri.Incident) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.init()
	s.incidents[in.Incident.Id] = in
}

// PutEvent adds or replaces an event. An event that names an incident is
// also listed in that incident's EventIDs.
func (s *Store) PutEvent(ev iri.Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.init()
	s.events[ev.Event.Id] = ev
	if in, ok := s.incidents[ev.IncidentID]; ok && !contains(in.EventIDs, ev.Event.Id) {
		in.EventIDs = append(append([]string{}, in.EventIDs...), ev.Event.Id)
		s.incidents[ev.IncidentID] = in
	}
}

// SetResourceStatus fixes a resource's current status, overriding the one
// its events imply.
func (s *Store) SetResourceStatus(resourceID string, st api.Status) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.init()
	s.status[resourceID] = st
}

// ResourceStatus reports, for each resource, the status set with
// SetResourceStatus, else the status of its latest event. Resources with
// neither are left out (unknown).
func (s *Store) ResourceStatus(_ context.Context, ids []string) (map[string]api.Status, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := map[string]api.Status{}
	latest := map[string]api.Event{}
	for _, ev := range s.events {
		if cur, ok := latest[ev.ResourceID]; !ok || ev.Event.OccurredAt.After(cur.OccurredAt) {
			latest[ev.ResourceID] = ev.Event
		}
	}
	for _, id := range ids {
		if st, ok := s.status[id]; ok {
			out[id] = st
		} else if ev, ok := latest[id]; ok {
			out[id] = ev.Status
		}
	}
	return out, nil
}

// Incidents lists incidents, newest start first, filtered by params.
func (s *Store) Incidents(_ context.Context, params api.GetIncidentsParams) ([]iri.Incident, error) {
	s.mu.RLock()
	list := make([]iri.Incident, 0, len(s.incidents))
	for _, in := range s.incidents {
		list = append(list, in)
	}
	s.mu.RUnlock()
	sort.Slice(list, func(i, j int) bool {
		a, b := list[i].Incident, list[j].Incident
		if !a.Start.Equal(b.Start) {
			return a.Start.After(b.Start)
		}
		return a.Id < b.Id
	})
	return iri.FilterIncidents(list, params), nil
}

// Incident returns one incident.
func (s *Store) Incident(_ context.Context, id string) (iri.Incident, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	in, ok := s.incidents[id]
	if !ok {
		return iri.Incident{}, iri.NotFound("No incident %q.", id)
	}
	return in, nil
}

// Events lists events, newest first, filtered by params.
func (s *Store) Events(_ context.Context, params api.GetEventsByIncidentParams) ([]iri.Event, error) {
	s.mu.RLock()
	list := make([]iri.Event, 0, len(s.events))
	for _, ev := range s.events {
		list = append(list, ev)
	}
	s.mu.RUnlock()
	sort.Slice(list, func(i, j int) bool {
		a, b := list[i].Event, list[j].Event
		if !a.OccurredAt.Equal(b.OccurredAt) {
			return a.OccurredAt.After(b.OccurredAt)
		}
		return a.Id < b.Id
	})
	return iri.FilterEvents(list, params), nil
}

// Event returns one event.
func (s *Store) Event(_ context.Context, id string) (iri.Event, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	ev, ok := s.events[id]
	if !ok {
		return iri.Event{}, iri.NotFound("No event %q.", id)
	}
	return ev, nil
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}
