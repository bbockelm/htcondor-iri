package admin

import (
	"context"
	"errors"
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
// has no until-time.
const DefaultRetryAfter = 300 * time.Second

// refreshTimeout bounds one read of the mode in the background.
const refreshTimeout = 10 * time.Second

// MaintenanceIncidentName is the name of the incident maintenance opens.
const MaintenanceIncidentName = "Maintenance"

// ExpiredBy is the SetBy of the normal mode an until-time put in place.
const ExpiredBy = "htcondor-iri (until-time reached)"

// Expired reports whether m, as stored, has reached its until-time at now.
func Expired(m store.Mode, now time.Time) bool {
	return m.Mode != store.ModeNormal && m.Mode != "" && m.Until != nil && !now.Before(*m.Until)
}

// Effective is st as it applies at now: a read-only or maintenance mode
// whose until-time has come is normal from that time, whether or not a
// process has stored the change yet. Every process computes the same.
func Effective(st store.ServiceState, now time.Time) store.ServiceState {
	if Expired(st.Mode, now) {
		st.Mode = store.Mode{Mode: store.ModeNormal, Since: st.Mode.Until.UTC(), SetBy: ExpiredBy}
	}
	return st
}

// Load reads the mode and the overrides now, storing the end of a mode
// whose until-time has come. A server calls it once at start, so a stored
// mode applies from its first request; on failure the mode stays normal
// and requests read again.
func (s *Service) Load(ctx context.Context) error {
	gen := s.generation()
	st, err := s.read(ctx)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.readAt = s.o.Now()
	if s.gen == gen {
		s.state = st
	}
	return nil
}

// Seed starts s from the mode and overrides p knows, for a service that
// replaces p (a reconfig): they stand until s reads the table.
func (s *Service) Seed(p *Service) {
	p.mu.Lock()
	st := p.state
	p.mu.Unlock()
	st.Overrides = slices.Clone(st.Overrides)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state = st
	s.gen++
}

// generation is the count of changes this process made to its copy.
func (s *Service) generation() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gen
}

// read reads the table and, when the stored mode has reached its
// until-time, stores its end (expire) and reads again.
func (s *Service) read(ctx context.Context) (store.ServiceState, error) {
	st, err := s.o.Store.ServiceState(ctx)
	if err != nil || !Expired(st.Mode, s.o.Now()) {
		return st, err
	}
	if _, err := s.expire(ctx, st.Mode); err != nil {
		s.o.Logger.Warn("the service mode reached its until-time but its end cannot be stored", "error", err, "mode", st.Mode.Mode)
	}
	return s.o.Store.ServiceState(ctx)
}

// expire stores the end of raw, a mode whose until-time has come: normal
// from that time, and for maintenance its incident resolved at that time.
// Of several processes doing so, one writes (a conditional replace of the
// mode ad) and records the audit event; it reports whether this one did.
func (s *Service) expire(ctx context.Context, raw store.Mode) (bool, error) {
	m := store.Mode{Mode: store.ModeNormal, Since: raw.Until.UTC(), SetBy: ExpiredBy}
	ok, err := s.o.Store.ReplaceMode(ctx, raw, m)
	if err != nil || !ok {
		return false, err
	}
	var incErr error
	if raw.Mode == store.ModeMaintenance && raw.IncidentID != "" {
		incErr = s.resolveMaintenance(ctx, raw.IncidentID, *raw.Until)
	}
	s.update(func(st *store.ServiceState) { st.Mode = m })
	s.changed()
	e := s.event(Caller{Surface: SurfaceSystem}, OpSetMode, "expire", m.Mode)
	e.Details["Mode"], e.Details["Previous"], e.Details["Incident"] = m.Mode, raw.Mode, raw.IncidentID
	e.Details["Until"] = raw.Until.UTC().Format(time.RFC3339)
	s.record(ctx, e, incErr)
	s.o.Logger.Info("service mode reached its until-time", "previous", raw.Mode, "until", raw.Until.UTC())
	return true, nil
}

// resolveMaintenance resolves the maintenance incident id at end. An
// incident gone from the table needs nothing; one that cannot be read is
// an error.
func (s *Service) resolveMaintenance(ctx context.Context, id string, end time.Time) error {
	inc, found, err := s.maintenance(ctx, id)
	if err != nil || !found {
		return err
	}
	return s.resolveRead(ctx, inc, end)
}

// maintenance reads the maintenance incident id: found false when the
// table has none.
func (s *Service) maintenance(ctx context.Context, id string) (store.Incident, bool, error) {
	inc, err := s.o.Store.Incident(ctx, id)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return store.Incident{}, false, nil
	case err != nil:
		e := iri.Unavailable("The maintenance incident %s cannot be read: htcondordb is unavailable.", id)
		e.Err = err
		return store.Incident{}, false, e
	}
	return inc, true, nil
}

// resolveRead resolves inc, as read, at end.
func (s *Service) resolveRead(ctx context.Context, inc store.Incident, end time.Time) error {
	evs, err := s.resolveIncident(&inc, Resolution{End: &end})
	if err == nil {
		err = s.writeIncident(ctx, inc, evs)
	}
	return err
}

// State returns the mode and the overrides as this process knows them,
// as they apply now (Effective). When the copy is older than ModeTTL, one
// background read refreshes it for later calls; this one is answered
// from the copy. A failed read keeps the copy, and the next read waits
// another ModeTTL.
func (s *Service) State() store.ServiceState {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.o.Now()
	if !s.refreshing && (s.readAt.IsZero() || now.Sub(s.readAt) >= s.o.ModeTTL) {
		s.refreshing = true
		go s.refresh()
	}
	return Effective(s.state, now)
}

func (s *Service) refresh() {
	ctx, cancel := context.WithTimeout(context.Background(), refreshTimeout)
	defer cancel()
	gen := s.generation()
	st, err := s.read(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refreshing = false
	s.readAt = s.o.Now()
	if s.gen != gen {
		// This process changed its copy while the read was out: the read
		// may predate that change, and the copy is newer.
		return
	}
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
	s.gen++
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
	detail := what + ". Reads are served; changes are refused until the service resumes."
	wait := DefaultRetryAfter
	if m.Until != nil && m.Until.After(now) {
		// The mode ends then (Effective), so the client may retry then.
		wait = m.Until.Sub(now)
		detail += " It ends at " + m.Until.UTC().Format(time.RFC3339) + "."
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
	// Until is when the mode ends by itself (normal again, and a
	// maintenance incident resolved); read-only and maintenance only, in
	// the future. Clients are told it in Retry-After.
	Until *time.Time
}

// SetMode sets the service mode. Entering maintenance opens an incident on
// every configured resource; changing the message or until-time in
// maintenance updates it; leaving maintenance resolves it.
func (s *Service) SetMode(ctx context.Context, c Caller, in ModeInput) (store.Mode, error) {
	s.setMu.Lock()
	defer s.setMu.Unlock()
	m, prev, err := s.newMode(ctx, c, in)
	var incident func(context.Context) error
	if err == nil {
		// Read what the incident needs before anything is written.
		m.IncidentID, incident, err = s.maintenancePlan(ctx, prev, m)
	}
	if err == nil {
		// The mode first, replacing the one read: a change another
		// process made meanwhile is not overwritten.
		var ok bool
		if ok, err = s.o.Store.ReplaceMode(ctx, prev, m); err != nil {
			err = storeError(err)
		} else if !ok {
			err = iri.Conflict(0, "The service mode changed while this change was made; read it and try again.")
		}
	}
	if err == nil {
		s.update(func(st *store.ServiceState) { st.Mode = m })
		s.changed()
		if ierr := incident(ctx); ierr != nil {
			e := iri.Unavailable("The service is now %s, but its maintenance incident was not stored: htcondordb is unavailable.", m.Mode)
			e.Err = ierr
			err = &failedWith{error: e, reason: "incident_not_stored"}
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
	m := store.Mode{Mode: in.Mode, Message: store.CleanText(in.Message), Until: truncate(in.Until), Since: now, SetBy: c.User}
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
	// A stored mode past its until-time ends first, so it is not the one
	// this change replaces.
	st, err := s.read(ctx)
	if err != nil {
		return m, store.Mode{Mode: s.Mode().Mode}, storeError(err)
	}
	return m, st.Mode, nil
}

// maintenancePlan reads what the change from prev to m does to the
// maintenance incident, and returns the incident m keeps and the write to
// make once m is stored: open one on entering maintenance (or when the
// one prev names is gone from the table), update it when m stays in
// maintenance, resolve it on leaving. An incident that cannot be read
// stops the change before anything is written.
func (s *Service) maintenancePlan(ctx context.Context, prev, m store.Mode) (string, func(context.Context) error, error) {
	in, out := prev.Mode == store.ModeMaintenance && prev.IncidentID != "", m.Mode == store.ModeMaintenance
	nothing := func(context.Context) error { return nil }
	var cur store.Incident
	found := false
	if in {
		var err error
		if cur, found, err = s.maintenance(ctx, prev.IncidentID); err != nil {
			return "", nil, err
		}
	}
	desc := m.Message
	if desc == "" {
		desc = "The service is in maintenance: reads are served and changes are refused."
	}
	switch {
	case out && found:
		cur.Description, cur.End, cur.LastModified = desc, m.Until, m.Since
		if cur.End != nil && cur.End.Before(cur.Start) {
			cur.End = &cur.Start
		}
		return cur.ID, func(ctx context.Context) error { return s.writeIncident(ctx, cur, nil) }, nil
	case out:
		inc := store.Incident{
			ID: uuid.NewString(), Name: MaintenanceIncidentName, Description: desc, Status: api.Degraded,
			Type: api.Planned, Resolution: api.ResolutionUnresolved, Start: m.Since, End: m.Until, LastModified: m.Since,
		}
		for _, r := range s.o.Resources {
			inc.ResourceIDs = append(inc.ResourceIDs, r.ID)
		}
		return inc.ID, func(ctx context.Context) error {
			return s.writeIncident(ctx, inc, statusEvents(inc, inc.Start, "Maintenance started: "+string(inc.Status)))
		}, nil
	case found:
		return "", func(ctx context.Context) error { return s.resolveRead(ctx, cur, m.Since) }, nil
	}
	return "", nothing, nil
}
