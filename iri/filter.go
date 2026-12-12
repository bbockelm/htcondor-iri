package iri

import (
	"slices"
	"strings"

	"github.com/bbockelm/htcondor-iri/api"
)

// FilterIncidents applies the getIncidents query to a list of incidents,
// with the reference implementation's semantics: name matches exactly,
// description as a substring; from selects incidents starting at or after
// it, to those that ended before it, and time those in progress at that
// instant; then offset and limit. The result is never nil.
func FilterIncidents(list []Incident, p api.GetIncidentsParams) []Incident {
	var out []Incident
	for _, in := range list {
		i := in.Incident
		if p.Name != nil && (i.Name == nil || *i.Name != *p.Name) {
			continue
		}
		if p.Description != nil && (i.Description == nil || !strings.Contains(*i.Description, *p.Description)) {
			continue
		}
		if p.Status != nil && i.Status != *p.Status {
			continue
		}
		if p.Type != nil && i.Type != *p.Type {
			continue
		}
		if p.Resolution != nil && i.Resolution != *p.Resolution {
			continue
		}
		if p.ResourceId != nil && !slices.Contains(in.ResourceIDs, *p.ResourceId) {
			continue
		}
		if !modifiedSince(i.LastModified, p.ModifiedSince) {
			continue
		}
		if p.From != nil && i.Start.Before(*p.From) {
			continue
		}
		if p.To != nil && (i.End == nil || !i.End.Before(*p.To)) {
			continue
		}
		if p.Time != nil && (i.Start.After(*p.Time) || (i.End != nil && !i.End.After(*p.Time))) {
			continue
		}
		out = append(out, in)
	}
	return paginate(out, pageOf(p.Offset, p.Limit))
}

// FilterEvents applies the getEventsByIncident query to a list of events:
// name matches exactly, description as a substring; from selects events at
// or after it, to those before it, time those at exactly that instant;
// then offset and limit. The result is never nil.
func FilterEvents(list []Event, p api.GetEventsByIncidentParams) []Event {
	var out []Event
	for _, ev := range list {
		e := ev.Event
		if p.IncidentId != nil && ev.IncidentID != *p.IncidentId {
			continue
		}
		if p.ResourceId != nil && ev.ResourceID != *p.ResourceId {
			continue
		}
		if p.Name != nil && (e.Name == nil || *e.Name != *p.Name) {
			continue
		}
		if p.Description != nil && (e.Description == nil || !strings.Contains(*e.Description, *p.Description)) {
			continue
		}
		if p.Status != nil && e.Status != *p.Status {
			continue
		}
		if !modifiedSince(e.LastModified, p.ModifiedSince) {
			continue
		}
		if p.From != nil && e.OccurredAt.Before(*p.From) {
			continue
		}
		if p.To != nil && !e.OccurredAt.Before(*p.To) {
			continue
		}
		if p.Time != nil && !e.OccurredAt.Equal(*p.Time) {
			continue
		}
		out = append(out, ev)
	}
	return paginate(out, pageOf(p.Offset, p.Limit))
}
