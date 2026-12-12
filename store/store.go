// Package store keeps incidents and events, the status facts operators
// change while the server runs, in two htcondordb tables: iri_incidents and
// iri_events. One ad per incident or event, keyed by its id.
//
// The tables are meant to be owned by the server's identity
// (HTCONDORDB_TABLE_IRI_INCIDENTS_OWNER and HTCONDORDB_TABLE_IRI_EVENTS_OWNER),
// so only htcondor-iri and its CLI can write them; every reader sees the
// same rows. Nothing secret is stored: incidents and events are public
// through the status API.
package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/PelicanPlatform/classad/classad"

	"github.com/bbockelm/htcondor-iri/api"
)

// Table names in htcondordb.
const (
	IncidentsTable = "iri_incidents"
	EventsTable    = "iri_events"
)

// OwnedTables are htcondordb's tables only the server's identity may
// write: each needs HTCONDORDB_TABLE_<NAME>_OWNER on htcondordb's host.
var OwnedTables = []string{IncidentsTable, EventsTable, ServiceTable,
	"iri_allocations", "iri_allocation_changes", "iri_usage_ledger", "iri_usage_running", "iri_metrics", "iri_identity_links"}

// OwnerKnob is the htcondordb knob that gives table to one identity.
func OwnerKnob(table string) string { return "HTCONDORDB_TABLE_" + strings.ToUpper(table) + "_OWNER" }

// ClassAd attribute names of the stored ads.
const (
	attrMyType       = "MyType"
	attrID           = "Id"
	attrName         = "Name"
	attrDescription  = "Description"
	attrStatus       = "Status"
	attrType         = "Type"
	attrResolution   = "Resolution"
	attrStart        = "Start"
	attrEnd          = "End"
	attrLastModified = "LastModified"
	attrResourceIDs  = "ResourceIds"
	attrOccurredAt   = "OccurredAt"
	attrResourceID   = "ResourceId"
	attrIncidentID   = "IncidentId"

	incidentAdType = "IriIncident"
	eventAdType    = "IriEvent"
)

// maxRows bounds one table read. Incidents and events are written by
// operators, a few a week; this is far above any real table.
const maxRows = 100000

// DB is the part of htcondordb the store uses.
type DB interface {
	// Query returns the ads (old ClassAd text) of table matching
	// constraint, at most limit of them. A table that does not exist yet
	// has no rows.
	Query(ctx context.Context, table, constraint string, limit int) ([]string, error)
	// Put stores each ad (old ClassAd text) under its key in table, in one
	// transaction, replacing an existing ad with the same key and creating
	// the table if it does not exist.
	Put(ctx context.Context, table string, ads map[string]string) error
}

// Incident is a stored incident.
type Incident struct {
	ID           string           `json:"id"`
	Name         string           `json:"name"`
	Description  string           `json:"description"`
	Status       api.Status       `json:"status"`
	Type         api.IncidentType `json:"type"`
	Resolution   api.Resolution   `json:"resolution"`
	Start        time.Time        `json:"start"`
	End          *time.Time       `json:"end"`
	LastModified time.Time        `json:"last_modified"`
	ResourceIDs  []string         `json:"resource_ids"`
}

// Finished reports whether the incident is over at now: it has ended, or
// it was resolved as completed or cancelled.
func (in Incident) Finished(now time.Time) bool {
	if in.End != nil && !in.End.After(now) {
		return true
	}
	return in.Resolution == api.ResolutionCompleted || in.Resolution == api.ResolutionCancelled
}

// Event is a stored event.
type Event struct {
	ID           string     `json:"id"`
	Name         string     `json:"name"`
	Description  string     `json:"description"`
	Status       api.Status `json:"status"`
	OccurredAt   time.Time  `json:"occurred_at"`
	LastModified time.Time  `json:"last_modified"`
	ResourceID   string     `json:"resource_id"`
	IncidentID   string     `json:"incident_id,omitempty"` // "" for an event outside any incident
}

// Store reads and writes incidents and events.
type Store struct {
	db DB
}

// New returns a Store over db.
func New(db DB) *Store { return &Store{db: db} }

// ErrNotFound is returned for an id that names no stored record.
var ErrNotFound = errors.New("not found")

// Incidents returns every stored incident, newest start first.
func (s *Store) Incidents(ctx context.Context) ([]Incident, error) {
	return s.incidents(ctx, "true")
}

// Incident returns one incident.
func (s *Store) Incident(ctx context.Context, id string) (Incident, error) {
	list, err := s.incidents(ctx, attrID+" == "+quote(id))
	if err != nil {
		return Incident{}, err
	}
	if len(list) == 0 {
		return Incident{}, fmt.Errorf("incident %s: %w", id, ErrNotFound)
	}
	return list[0], nil
}

func (s *Store) incidents(ctx context.Context, constraint string) ([]Incident, error) {
	rows, err := s.db.Query(ctx, IncidentsTable, constraint, maxRows)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", IncidentsTable, err)
	}
	out := make([]Incident, 0, len(rows))
	for _, r := range rows {
		in, err := decodeIncident(r)
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", IncidentsTable, err)
		}
		out = append(out, in)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Start.Equal(out[j].Start) {
			return out[i].Start.After(out[j].Start)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// Events returns every stored event, newest first.
func (s *Store) Events(ctx context.Context) ([]Event, error) {
	return s.events(ctx, "true")
}

// Event returns one event.
func (s *Store) Event(ctx context.Context, id string) (Event, error) {
	list, err := s.events(ctx, attrID+" == "+quote(id))
	if err != nil {
		return Event{}, err
	}
	if len(list) == 0 {
		return Event{}, fmt.Errorf("event %s: %w", id, ErrNotFound)
	}
	return list[0], nil
}

func (s *Store) events(ctx context.Context, constraint string) ([]Event, error) {
	rows, err := s.db.Query(ctx, EventsTable, constraint, maxRows)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", EventsTable, err)
	}
	out := make([]Event, 0, len(rows))
	for _, r := range rows {
		ev, err := decodeEvent(r)
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", EventsTable, err)
		}
		out = append(out, ev)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].OccurredAt.Equal(out[j].OccurredAt) {
			return out[i].OccurredAt.After(out[j].OccurredAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// PutIncident stores in, replacing a stored incident with its id.
func (s *Store) PutIncident(ctx context.Context, in Incident) error {
	if err := in.validate(); err != nil {
		return err
	}
	return s.db.Put(ctx, IncidentsTable, map[string]string{in.ID: encodeIncident(in)})
}

// PutEvents stores events, replacing stored events with their ids.
func (s *Store) PutEvents(ctx context.Context, evs ...Event) error {
	if len(evs) == 0 {
		return nil
	}
	ads := make(map[string]string, len(evs))
	for _, ev := range evs {
		if err := ev.validate(); err != nil {
			return err
		}
		ads[ev.ID] = encodeEvent(ev)
	}
	return s.db.Put(ctx, EventsTable, ads)
}

// Statuses, incident types and resolutions the specification allows.
var (
	Statuses    = []api.Status{api.Up, api.Degraded, api.Down, api.Unknown}
	Types       = []api.IncidentType{api.Planned, api.Unplanned, api.Reservation}
	Resolutions = []api.Resolution{api.ResolutionUnresolved, api.ResolutionCompleted, api.ResolutionExtended, api.ResolutionCancelled, api.ResolutionPending}
)

func (in Incident) validate() error {
	var errs []string
	if in.ID == "" {
		errs = append(errs, "no id")
	}
	if !slices.Contains(Statuses, in.Status) {
		errs = append(errs, fmt.Sprintf("status %q is not one of %v", in.Status, Statuses))
	}
	if !slices.Contains(Types, in.Type) {
		errs = append(errs, fmt.Sprintf("type %q is not one of %v", in.Type, Types))
	}
	if !slices.Contains(Resolutions, in.Resolution) {
		errs = append(errs, fmt.Sprintf("resolution %q is not one of %v", in.Resolution, Resolutions))
	}
	if in.Start.IsZero() {
		errs = append(errs, "no start time")
	}
	if in.End != nil && in.End.Before(in.Start) {
		errs = append(errs, "end is before start")
	}
	for _, r := range in.ResourceIDs {
		if r == "" || strings.Contains(r, ",") {
			errs = append(errs, fmt.Sprintf("resource id %q", r))
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("invalid incident: %s", strings.Join(errs, "; "))
	}
	return nil
}

func (ev Event) validate() error {
	var errs []string
	if ev.ID == "" {
		errs = append(errs, "no id")
	}
	if !slices.Contains(Statuses, ev.Status) {
		errs = append(errs, fmt.Sprintf("status %q is not one of %v", ev.Status, Statuses))
	}
	if ev.ResourceID == "" {
		errs = append(errs, "no resource")
	}
	if ev.OccurredAt.IsZero() {
		errs = append(errs, "no time")
	}
	if len(errs) > 0 {
		return fmt.Errorf("invalid event: %s", strings.Join(errs, "; "))
	}
	return nil
}

// ---- ClassAd encoding ----

// CleanText is s as the tables store it: each control character (a line
// break, a tab) becomes a space. htcondordb takes ads in the old ClassAd
// syntax, one attribute per line, whose strings cannot carry a line
// break.
func CleanText(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
}

func encodeIncident(in Incident) string {
	ad := classad.New()
	ad.InsertAttrString(attrMyType, incidentAdType)
	ad.InsertAttrString(attrID, in.ID)
	ad.InsertAttrString(attrName, CleanText(in.Name))
	ad.InsertAttrString(attrDescription, CleanText(in.Description))
	ad.InsertAttrString(attrStatus, string(in.Status))
	ad.InsertAttrString(attrType, string(in.Type))
	ad.InsertAttrString(attrResolution, string(in.Resolution))
	ad.InsertAttr(attrStart, in.Start.Unix())
	if in.End != nil {
		ad.InsertAttr(attrEnd, in.End.Unix())
	}
	ad.InsertAttr(attrLastModified, in.LastModified.Unix())
	ad.InsertAttrString(attrResourceIDs, strings.Join(in.ResourceIDs, ","))
	return ad.MarshalOld()
}

func encodeEvent(ev Event) string {
	ad := classad.New()
	ad.InsertAttrString(attrMyType, eventAdType)
	ad.InsertAttrString(attrID, ev.ID)
	ad.InsertAttrString(attrName, CleanText(ev.Name))
	ad.InsertAttrString(attrDescription, CleanText(ev.Description))
	ad.InsertAttrString(attrStatus, string(ev.Status))
	ad.InsertAttr(attrOccurredAt, ev.OccurredAt.Unix())
	ad.InsertAttr(attrLastModified, ev.LastModified.Unix())
	ad.InsertAttrString(attrResourceID, ev.ResourceID)
	if ev.IncidentID != "" {
		ad.InsertAttrString(attrIncidentID, ev.IncidentID)
	}
	return ad.MarshalOld()
}

// parseAd reads an ad in either ClassAd syntax: htcondordb's table reads
// answer in the new one, "[a = 1; b = 2]".
func parseAd(text string) (*classad.ClassAd, error) {
	if t := strings.TrimSpace(text); strings.HasPrefix(t, "[") {
		return classad.Parse(t)
	}
	return classad.ParseOld(text)
}

func decodeIncident(text string) (Incident, error) {
	ad, err := parseAd(text)
	if err != nil {
		return Incident{}, err
	}
	in := Incident{
		ID:           str(ad, attrID),
		Name:         str(ad, attrName),
		Description:  str(ad, attrDescription),
		Status:       api.Status(str(ad, attrStatus)),
		Type:         api.IncidentType(str(ad, attrType)),
		Resolution:   api.Resolution(str(ad, attrResolution)),
		Start:        unix(ad, attrStart),
		LastModified: unix(ad, attrLastModified),
	}
	if _, ok := ad.EvaluateAttrInt(attrEnd); ok {
		t := unix(ad, attrEnd)
		in.End = &t
	}
	if ids := str(ad, attrResourceIDs); ids != "" {
		in.ResourceIDs = strings.Split(ids, ",")
	}
	if in.ID == "" {
		return Incident{}, errors.New("an incident ad without an Id")
	}
	if in.LastModified.IsZero() {
		in.LastModified = in.Start
	}
	return in, nil
}

func decodeEvent(text string) (Event, error) {
	ad, err := parseAd(text)
	if err != nil {
		return Event{}, err
	}
	ev := Event{
		ID:           str(ad, attrID),
		Name:         str(ad, attrName),
		Description:  str(ad, attrDescription),
		Status:       api.Status(str(ad, attrStatus)),
		OccurredAt:   unix(ad, attrOccurredAt),
		LastModified: unix(ad, attrLastModified),
		ResourceID:   str(ad, attrResourceID),
		IncidentID:   str(ad, attrIncidentID),
	}
	if ev.ID == "" {
		return Event{}, errors.New("an event ad without an Id")
	}
	if ev.LastModified.IsZero() {
		ev.LastModified = ev.OccurredAt
	}
	return ev, nil
}

func str(ad *classad.ClassAd, attr string) string {
	v, _ := ad.EvaluateAttrString(attr)
	return v
}

func unix(ad *classad.ClassAd, attr string) time.Time {
	v, ok := ad.EvaluateAttrInt(attr)
	if !ok {
		return time.Time{}
	}
	return time.Unix(v, 0).UTC()
}

// quote renders s as a ClassAd string literal.
func quote(s string) string { return classad.Quote(s) }
