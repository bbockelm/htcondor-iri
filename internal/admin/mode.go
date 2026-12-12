package admin

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/bbockelm/htcondor-iri/api"
	"github.com/bbockelm/htcondor-iri/iri"
	"github.com/bbockelm/htcondor-iri/store"
)

// DefaultRetryAfter is the Retry-After of a refused change when the mode
// has no until-time, or it has passed.
const DefaultRetryAfter = 300 * time.Second

// refreshTimeout bounds one read of the mode in the background.
const refreshTimeout = 10 * time.Second

// MaintenanceIncidentName is the name of the incident maintenance opens.
const MaintenanceIncidentName = "Maintenance"

// Load reads the mode and the overrides now. A server calls it once at
// start, so a stored mode applies from its first request; on failure the
// mode stays normal and requests read again.
func (s *Service) Load(ctx context.Context) error {
	st, err := s.o.Store.ServiceState(ctx)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.state, s.readAt = st, s.o.Now()
	s.mu.Unlock()
	return nil
}

// State returns the mode and the overrides as this process knows them.
// When that copy is older than ModeTTL, one background read refreshes it
// for later calls; this one is answered from the copy. A failed read keeps
// the copy, and the next read waits another ModeTTL.
func (s *Service) State() store.ServiceState {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.refreshing && (s.readAt.IsZero() || s.o.Now().Sub(s.readAt) >= s.o.ModeTTL) {
		s.refreshing = true
		go s.refresh()
	}
	return s.state
}

func (s *Service) refresh() {
	ctx, cancel := context.WithTimeout(context.Background(), refreshTimeout)
	defer cancel()
	st, err := s.o.Store.ServiceState(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refreshing = false
	s.readAt = s.o.Now()
	if err != nil {
		s.o.Logger.Warn("the service mode cannot be read; keeping the last one read", "error", err, "mode", s.state.Mode.Mode)
		return
	}
	if st.Mode.Mode != s.state.Mode.Mode {
		s.o.Logger.Info("service mode changed", "mode", st.Mode.Mode, "set_by", st.Mode.SetBy)
	}
	s.state = st
}

// Mode is the service mode as this process knows it (see State).
func (s *Service) Mode() store.Mode { return s.State().Mode }

// update changes this process's copy after a change it stored.
func (s *Service) update(f func(*store.ServiceState)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.state
	st.Overrides = slices.Clone(st.Overrides)
	f(&st)
	slices.SortFunc(st.Overrides, func(a, b store.Override) int {
		switch {
		case a.ResourceID < b.ResourceID:
			return -1
		case a.ResourceID > b.ResourceID:
			return 1
		}
		return 0
	})
	s.state = st
}

// WriteGate is iri.Deps.WriteGate: nil in normal mode; otherwise a 503
// saying why, with Retry-After.
func (s *Service) WriteGate(_ context.Context) *iri.Error {
	m := s.Mode()
	if m.Mode == store.ModeNormal || m.Mode == "" {
		return nil
	}
	return refusal(m, s.o.Now())
}

// refusal is the answer to a change refused in mode m.
func refusal(m store.Mode, now time.Time) *iri.Error {
	what := "The service is read-only"
	if m.Mode == store.ModeMaintenance {
		what = "The service is in maintenance"
	}
	if m.Message != "" {
		what += ": " + m.Message
	}
	detail := what + ". Reads are served; changes are refused until an administrator resumes the service."
	wait := DefaultRetryAfter
	if m.Until != nil && m.Until.After(now) {
		wait = m.Until.Sub(now)
		detail += " Expected back by " + m.Until.UTC().Format(time.RFC3339) + "."
	}
	e := iri.NewError(http.StatusServiceUnavailable, "%s", detail)
	e.Header = http.Header{"Retry-After": {strconv.Itoa(max(1, int(math.Ceil(wait.Seconds()))))}}
	return e
}

// ModeInput sets the service mode.
type ModeInput struct {
	// Mode: normal, read-only or maintenance. Required.
	Mode string
	// Message tells users why; read-only and maintenance only.
	Message string
	// Until is when the service is expected back; read-only and
	// maintenance only, in the future. Clients are told it in
	// Retry-After; the mode does not end by itself.
	Until *time.Time
}

// SetMode sets the service mode. Entering maintenance opens an incident on
// every configured resource; changing the message or until-time in
// maintenance updates it; leaving maintenance resolves it.
func (s *Service) SetMode(ctx context.Context, c Caller, in ModeInput) (store.Mode, error) {
	m, prev, err := s.newMode(ctx, c, in)
	var incidentErr error
	if err == nil {
		m.IncidentID, incidentErr = s.maintenanceIncident(ctx, prev, m)
		err = incidentErr
	}
	if err == nil {
		if err = s.o.Store.PutMode(ctx, m); err != nil {
			err = storeError(err)
		} else {
			s.update(func(st *store.ServiceState) { st.Mode = m })
			s.changed()
		}
	}
	e := s.event(c, OpSetMode, "set", m.Mode)
	e.Details["Mode"], e.Details["Previous"], e.Details["Incident"] = m.Mode, prev.Mode, m.IncidentID
	e.Details["Until"] = ""
	if m.Until != nil {
		e.Details["Until"] = m.Until.Format(time.RFC3339)
	}
	if m.Message != "" {
		e.Details["Message"] = clip(m.Message)
	}
	s.record(ctx, e, err)
	if err != nil {
		return store.Mode{}, err
	}
	return m, nil
}

// newMode validates in and reads the stored mode it replaces.
func (s *Service) newMode(ctx context.Context, c Caller, in ModeInput) (store.Mode, store.Mode, error) {
	now := s.now()
	var p problems
	m := store.Mode{Mode: in.Mode, Message: in.Message, Until: truncate(in.Until), Since: now, SetBy: c.User}
	switch {
	case in.Mode == "":
		p.add("mode", "is required (one of %v)", store.Modes)
	case !slices.Contains(store.Modes, in.Mode):
		p.add("mode", "%q is not one of %v", in.Mode, store.Modes)
	case in.Mode == store.ModeNormal:
		if in.Message != "" {
			p.add("message", "only read-only and maintenance take a message")
		}
		if in.Until != nil {
			p.add("until", "only read-only and maintenance take an until time")
		}
	}
	checkLen(&p, "message", in.Message, maxMessage)
	if m.Until != nil && !m.Until.After(now) {
		p.add("until", "is not in the future")
	}
	if err := p.err(); err != nil {
		return m, store.Mode{Mode: s.Mode().Mode}, err
	}
	st, err := s.o.Store.ServiceState(ctx)
	if err != nil {
		return m, store.Mode{Mode: s.Mode().Mode}, storeError(err)
	}
	return m, st.Mode, nil
}

// maintenanceIncident opens, updates or resolves the maintenance incident
// for the change from prev to m, and returns the incident m keeps.
func (s *Service) maintenanceIncident(ctx context.Context, prev, m store.Mode) (string, error) {
	in, out := prev.Mode == store.ModeMaintenance, m.Mode == store.ModeMaintenance
	desc := m.Message
	if desc == "" {
		desc = "The service is in maintenance: reads are served and changes are refused."
	}
	switch {
	case out && in && prev.IncidentID != "":
		inc, err := s.o.Store.Incident(ctx, prev.IncidentID)
		if err == nil {
			inc.Description, inc.End, inc.LastModified = desc, m.Until, m.Since
			if inc.End != nil && inc.End.Before(inc.Start) {
				inc.End = &inc.Start
			}
			return inc.ID, s.writeIncident(ctx, inc, nil)
		}
		// Gone from the table: open another.
		fallthrough
	case out:
		inc := store.Incident{
			ID: uuid.NewString(), Name: MaintenanceIncidentName, Description: desc, Status: api.Degraded,
			Type: api.Planned, Resolution: api.ResolutionUnresolved, Start: m.Since, End: m.Until, LastModified: m.Since,
		}
		for _, r := range s.o.Resources {
			inc.ResourceIDs = append(inc.ResourceIDs, r.ID)
		}
		if err := s.writeIncident(ctx, inc, statusEvents(inc, inc.Start, "Maintenance started: "+string(inc.Status))); err != nil {
			return "", err
		}
		return inc.ID, nil
	case in && prev.IncidentID != "":
		inc, err := s.o.Store.Incident(ctx, prev.IncidentID)
		if err != nil {
			s.o.Logger.Warn("the maintenance incident cannot be read to resolve it", "incident", prev.IncidentID, "error", err)
			return "", nil
		}
		evs, err := s.resolveIncident(&inc, Resolution{})
		if err != nil {
			return "", err
		}
		if err := s.writeIncident(ctx, inc, evs); err != nil {
			return "", fmt.Errorf("resolving the maintenance incident: %w", err)
		}
	}
	return "", nil
}
