// Package status is the deployment's iri.Status: incidents and events from
// htcondordb (package store), combined with live probes of the resources.
//
// A resource's current status is the worse of two answers, where unknown
// counts as no answer:
//
//   - its live probe: for a compute resource, whether the schedd answers
//     and (in AP mode) whether the pool has execute slots; for a filesystem
//     resource, whether its root is present (co-located only);
//   - the status of its latest event that has occurred and does not belong
//     to a finished incident (one that has ended, or was resolved as
//     completed or cancelled).
//
// An administrator's override (store.Override) replaces both while it is
// set.
//
// While the compute probe finds the schedd unreachable, one generated
// incident reports it.
//
// Everything here is public. Probes report only up, degraded, down or
// unknown, and the generated incident names no user, project or job.
package status

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/bbockelm/htcondor-iri/api"
	"github.com/bbockelm/htcondor-iri/iri"
	"github.com/bbockelm/htcondor-iri/store"
)

// Kind is what a resource's live status is probed by.
type Kind int

// Resource kinds.
const (
	// Compute resources share the compute probe.
	Compute Kind = iota
	// Filesystem resources are probed by their root.
	Filesystem
	// Other resources have no live probe.
	Other
)

// Resource is one resource whose status is reported.
type Resource struct {
	ID   string
	Kind Kind
	// Root is a filesystem resource's root directory.
	Root string
}

// Probe is a live status answer and, for anything but up, why.
type Probe struct {
	Status api.Status
	Reason string
}

// ComputeProbe reports the status of the compute resources.
type ComputeProbe func(ctx context.Context) Probe

// FilesystemProbe reports the status of a filesystem root.
type FilesystemProbe func(ctx context.Context, root string) Probe

// Options configures New.
type Options struct {
	// Store holds incidents and events. Required.
	Store *store.Store
	// Resources lists every resource in the catalog.
	Resources []Resource
	// Compute probes the compute resources; nil reports them unknown.
	Compute ComputeProbe
	// Filesystem probes filesystem roots; nil reports them unknown (the
	// off-host topology, which has no view of the roots).
	Filesystem FilesystemProbe
	// IDNamespace scopes the ids of generated incidents (the facility id).
	IDNamespace string
	// ProbeTTL is how long a probe answer is reused. Default 15 s.
	ProbeTTL time.Duration
	// RecordsTTL is how long incidents and events read from the store are
	// reused. Default 2 s.
	RecordsTTL time.Duration
	// Now is the clock; nil means time.Now.
	Now    func() time.Time
	Logger *slog.Logger
}

// Service implements iri.Status. It is safe for concurrent use.
type Service struct {
	o Options

	probeMu   sync.Mutex
	probedAt  time.Time
	probes    map[string]Probe
	downSince time.Time // first compute probe that found the schedd down; zero while up

	recMu     sync.Mutex
	recAt     time.Time
	incidents []store.Incident
	events    []store.Event
	overrides map[string]api.Status
	have      bool // records were read once
	stale     bool // Invalidate: read again
}

var _ iri.Status = (*Service)(nil)

// New returns a Service.
func New(o Options) (*Service, error) {
	if o.Store == nil {
		return nil, errors.New("status: Store is required")
	}
	if o.ProbeTTL <= 0 {
		o.ProbeTTL = 15 * time.Second
	}
	if o.RecordsTTL <= 0 {
		o.RecordsTTL = 2 * time.Second
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	return &Service{o: o}, nil
}

// severity orders statuses for "the worse of": unknown is no answer.
func severity(s api.Status) int {
	switch s {
	case api.Up:
		return 1
	case api.Degraded:
		return 2
	case api.Down:
		return 3
	}
	return 0
}

func worse(a, b api.Status) api.Status {
	if severity(b) > severity(a) {
		return b
	}
	return a
}

// liveProbes returns every resource's probe answer, probing again when the
// last answers are older than ProbeTTL. Concurrent callers wait for one
// probe rather than each running their own.
func (s *Service) liveProbes(ctx context.Context) (map[string]Probe, time.Time) {
	s.probeMu.Lock()
	defer s.probeMu.Unlock()
	now := s.o.Now()
	if s.probes != nil && now.Sub(s.probedAt) < s.o.ProbeTTL {
		return s.probes, s.downSince
	}
	out := map[string]Probe{}
	var compute *Probe
	for _, r := range s.o.Resources {
		switch r.Kind {
		case Compute:
			if s.o.Compute == nil {
				continue
			}
			if compute == nil {
				p := s.o.Compute(ctx)
				compute = &p
				if p.Status == api.Down {
					if s.downSince.IsZero() {
						s.downSince = now
						s.o.Logger.Warn("compute resources down", "reason", p.Reason)
					}
				} else if !s.downSince.IsZero() {
					s.downSince = time.Time{}
					s.o.Logger.Info("compute resources no longer down", "status", p.Status)
				}
			}
			out[r.ID] = *compute
		case Filesystem:
			if s.o.Filesystem != nil {
				out[r.ID] = s.o.Filesystem(ctx, r.Root)
			}
		}
	}
	s.probes, s.probedAt = out, now
	return out, s.downSince
}

// records returns the stored incidents and events, reread when older than
// RecordsTTL. When a reread fails and earlier records exist, those are
// returned with the error logged, so the public status page keeps
// answering through a brief htcondordb outage.
func (s *Service) records(ctx context.Context) ([]store.Incident, []store.Event, error) {
	ins, evs, _, err := s.allRecords(ctx)
	return ins, evs, err
}

// allRecords is records with the resource status overrides. The
// overrides are read apart: when they cannot be read, the last ones read
// stay, and incidents and events are still answered.
func (s *Service) allRecords(ctx context.Context) ([]store.Incident, []store.Event, map[string]api.Status, error) {
	s.recMu.Lock()
	defer s.recMu.Unlock()
	now := s.o.Now()
	if s.have && !s.stale && now.Sub(s.recAt) < s.o.RecordsTTL {
		return s.incidents, s.events, s.overrides, nil
	}
	ins, err := s.o.Store.Incidents(ctx)
	var evs []store.Event
	if err == nil {
		evs, err = s.o.Store.Events(ctx)
	}
	if err != nil {
		if s.have {
			s.o.Logger.Warn("incidents and events unavailable; serving the last ones read", "error", err, "age", now.Sub(s.recAt))
			return s.incidents, s.events, s.overrides, nil
		}
		return nil, nil, nil, err
	}
	ovr := s.overrides
	if st, err := s.o.Store.ServiceState(ctx); err != nil {
		s.o.Logger.Warn("resource status overrides unavailable; keeping the last ones read", "error", err)
	} else {
		ovr = map[string]api.Status{}
		for _, o := range st.Overrides {
			ovr[o.ResourceID] = o.Status
		}
	}
	s.incidents, s.events, s.overrides, s.recAt, s.have, s.stale = ins, evs, ovr, now, true, false
	return ins, evs, ovr, nil
}

// Invalidate makes the next read go to the store: a change this process
// made shows at once. If that read fails, the records read before are
// still answered.
func (s *Service) Invalidate() {
	s.recMu.Lock()
	defer s.recMu.Unlock()
	s.stale = true
}

// ResourceStatus implements iri.Status.
func (s *Service) ResourceStatus(ctx context.Context, ids []string) (map[string]api.Status, error) {
	probes, _ := s.liveProbes(ctx)
	now := s.o.Now()
	reported := map[string]api.Status{}
	ins, evs, overrides, err := s.allRecords(ctx)
	if err != nil {
		// Live answers alone are still worth reporting.
		s.o.Logger.Warn("resource status without incidents and events", "error", err)
	} else {
		finished := map[string]bool{}
		for _, in := range ins {
			if in.Finished(now) {
				finished[in.ID] = true
			}
		}
		latest := map[string]store.Event{}
		for _, ev := range evs {
			if ev.OccurredAt.After(now) || (ev.IncidentID != "" && finished[ev.IncidentID]) {
				continue
			}
			if cur, ok := latest[ev.ResourceID]; !ok || ev.OccurredAt.After(cur.OccurredAt) {
				latest[ev.ResourceID] = ev
			}
		}
		for id, ev := range latest {
			reported[id] = ev.Status
		}
	}
	out := map[string]api.Status{}
	for _, id := range ids {
		st := worse(probes[id].Status, reported[id])
		if o, ok := overrides[id]; ok {
			st = o
		}
		if severity(st) > 0 {
			out[id] = st
		}
	}
	return out, nil
}

// generatedIncident is the incident reported while the compute probe finds
// the schedd unreachable.
func (s *Service) generatedIncident(ctx context.Context) (iri.Incident, bool) {
	probes, since := s.liveProbes(ctx)
	if since.IsZero() {
		return iri.Incident{}, false
	}
	var ids []string
	reason := ""
	for _, r := range s.o.Resources {
		if r.Kind == Compute {
			ids = append(ids, r.ID)
			reason = probes[r.ID].Reason
		}
	}
	id := uuid.NewSHA1(uuid.NameSpaceURL, fmt.Appendf(nil, "htcondor-iri/%s/generated-incident/schedd-unreachable/%d", s.o.IDNamespace, since.Unix())).String()
	name := "Schedd unreachable"
	desc := "The HTCondor schedd behind the compute resources does not answer. This incident is generated by htcondor-iri and closes when the schedd answers again."
	if reason != "" {
		desc += " Last probe: " + reason
	}
	start := since.UTC().Truncate(time.Second)
	return iri.Incident{
		Incident: api.Incident{
			Id:           id,
			Name:         &name,
			Description:  &desc,
			Status:       api.Down,
			Type:         api.Unplanned,
			Resolution:   api.ResolutionUnresolved,
			Start:        start,
			LastModified: start,
		},
		ResourceIDs: ids,
		EventIDs:    []string{},
	}, true
}

func toIncident(in store.Incident, events []string) iri.Incident {
	name, desc := in.Name, in.Description
	out := api.Incident{
		Id:           in.ID,
		Name:         &name,
		Description:  &desc,
		Status:       in.Status,
		Type:         in.Type,
		Resolution:   in.Resolution,
		Start:        in.Start,
		End:          in.End,
		LastModified: in.LastModified,
	}
	if events == nil {
		events = []string{}
	}
	ids := in.ResourceIDs
	if ids == nil {
		ids = []string{}
	}
	return iri.Incident{Incident: out, ResourceIDs: ids, EventIDs: events}
}

func toEvent(ev store.Event) iri.Event {
	name, desc := ev.Name, ev.Description
	return iri.Event{
		Event: api.Event{
			Id:           ev.ID,
			Name:         &name,
			Description:  &desc,
			Status:       ev.Status,
			OccurredAt:   ev.OccurredAt,
			LastModified: ev.LastModified,
		},
		ResourceID: ev.ResourceID,
		IncidentID: ev.IncidentID,
	}
}

// unavailable is the error for a read that htcondordb could not answer.
func unavailable(err error) error {
	e := iri.NewError(http.StatusServiceUnavailable, "Incidents and events are temporarily unavailable.")
	e.Err = err
	return e
}

// allIncidents returns the stored incidents with their event ids, then the
// generated one, newest start first.
func (s *Service) allIncidents(ctx context.Context) ([]iri.Incident, error) {
	ins, evs, err := s.records(ctx)
	if err != nil {
		return nil, unavailable(err)
	}
	byIncident := map[string][]string{}
	// evs is newest first; list each incident's events oldest first.
	for i := len(evs) - 1; i >= 0; i-- {
		if id := evs[i].IncidentID; id != "" {
			byIncident[id] = append(byIncident[id], evs[i].ID)
		}
	}
	out := make([]iri.Incident, 0, len(ins)+1)
	gen, ok := s.generatedIncident(ctx)
	for _, in := range ins {
		if ok && !gen.Incident.Start.Before(in.Start) {
			out = append(out, gen)
			ok = false
		}
		out = append(out, toIncident(in, byIncident[in.ID]))
	}
	if ok {
		out = append(out, gen)
	}
	return out, nil
}

// Incidents implements iri.Status.
func (s *Service) Incidents(ctx context.Context, params api.GetIncidentsParams) ([]iri.Incident, error) {
	list, err := s.allIncidents(ctx)
	if err != nil {
		return nil, err
	}
	return iri.FilterIncidents(list, params), nil
}

// Incident implements iri.Status.
func (s *Service) Incident(ctx context.Context, id string) (iri.Incident, error) {
	list, err := s.allIncidents(ctx)
	if err != nil {
		return iri.Incident{}, err
	}
	for _, in := range list {
		if in.Incident.Id == id {
			return in, nil
		}
	}
	return iri.Incident{}, iri.NotFound("No incident %q.", id)
}

// Events implements iri.Status.
func (s *Service) Events(ctx context.Context, params api.GetEventsByIncidentParams) ([]iri.Event, error) {
	_, evs, err := s.records(ctx)
	if err != nil {
		return nil, unavailable(err)
	}
	list := make([]iri.Event, 0, len(evs))
	for _, ev := range evs {
		list = append(list, toEvent(ev))
	}
	return iri.FilterEvents(list, params), nil
}

// Event implements iri.Status.
func (s *Service) Event(ctx context.Context, id string) (iri.Event, error) {
	_, evs, err := s.records(ctx)
	if err != nil {
		return iri.Event{}, unavailable(err)
	}
	for _, ev := range evs {
		if ev.ID == id {
			return toEvent(ev), nil
		}
	}
	return iri.Event{}, iri.NotFound("No event %q.", id)
}
