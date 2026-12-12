package admin

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/htcondor/golang-htcondor/audit"

	"github.com/bbockelm/htcondor-iri/api"
	"github.com/bbockelm/htcondor-iri/iri"
	"github.com/bbockelm/htcondor-iri/principal"
	"github.com/bbockelm/htcondor-iri/store"
)

// Surfaces, the value of an audit event's Details.Via.
const (
	SurfaceAPI = "api"
	SurfaceWeb = "web"
	SurfaceCLI = "cli"
	// SurfaceSystem is a change the server makes by itself: a mode
	// reaching its until-time.
	SurfaceSystem = "system"
)

// Caller is who asked for an operation, and through which surface.
type Caller struct {
	// Surface is SurfaceAPI, SurfaceWeb or SurfaceCLI.
	Surface string
	// User is the local account: the API caller's mapped account, or the
	// account the CLI runs as.
	User string
	// Principal is the API caller; nil for the CLI.
	Principal *principal.Principal
	// Peer and RequestID are the API request's client address and id.
	Peer, RequestID string
}

// CallerFrom is the caller of an API request: its principal, through the
// web interface when it presented a session token.
func CallerFrom(ctx context.Context) Caller {
	c := Caller{Surface: SurfaceAPI, Peer: iri.ClientAddr(ctx), RequestID: iri.RequestID(ctx)}
	if p, ok := principal.From(ctx); ok {
		c.User, c.Principal = p.LocalUser, &p
		if p.Session != "" {
			c.Surface = SurfaceWeb
		}
	}
	return c
}

// IsAdmin reports whether p may use the admin operations: its local
// account is one of admins (IRI_ADMINS), and its token was not signed by
// a temporary test key (htcondor-iri test-token), which never carries
// admin rights.
func IsAdmin(admins []string, p principal.Principal) bool {
	return p.TestKey == "" && p.LocalUser != "" && slices.Contains(admins, p.LocalUser)
}

// Resource is a configured resource.
type Resource struct {
	ID, Name, Kind string
}

// Options configures New.
type Options struct {
	// Store holds the incidents, events, mode and overrides. Required.
	Store *store.Store
	// Resources are the configured resources.
	Resources []Resource
	// Record records each operation's audit event; nil records nothing.
	Record func(ctx context.Context, e audit.AppEvent)
	// OnChange is called after each successful change (the status
	// backend's cache is dropped, so the change shows at once).
	OnChange func()
	// ModeTTL is how old the mode may be before a request reads it again
	// (in the background). Default 3 s.
	ModeTTL time.Duration
	// Now is the clock; nil means time.Now.
	Now    func() time.Time
	Logger *slog.Logger
	// Identities are the identity links' operations; nil answers 503.
	Identities *Identities
}

// Service runs the admin operations. It is safe for concurrent use.
type Service struct {
	o Options

	mu         sync.Mutex
	state      store.ServiceState
	readAt     time.Time // zero: never read
	refreshing bool
	// gen counts the changes this process made to state (update); a read
	// begun before one is discarded.
	gen uint64

	// setMu serializes SetMode in this process.
	setMu sync.Mutex
}

// New returns a Service. It does not read the store; Load does.
func New(o Options) (*Service, error) {
	if o.Store == nil {
		return nil, errors.New("admin: Store is required")
	}
	if o.ModeTTL <= 0 {
		o.ModeTTL = DefaultModeTTL
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	return &Service{o: o, state: store.ServiceState{Mode: store.Mode{Mode: store.ModeNormal}}}, nil
}

// DefaultModeTTL is Options.ModeTTL's default.
const DefaultModeTTL = 3 * time.Second

// Bounds on administrator text.
const (
	maxName        = 200
	maxDescription = 4000
	maxMessage     = 1000
)

func (s *Service) now() time.Time { return s.o.Now().UTC().Truncate(time.Second) }

// problems collects validation failures into one 422.
type problems struct{ e *iri.Error }

func (p *problems) add(field, format string, args ...any) {
	reason := fmt.Sprintf(format, args...)
	if p.e == nil {
		p.e = iri.Unprocessable(field, reason)
		return
	}
	p.e.InvalidParams = append(p.e.InvalidParams, iri.InvalidParam{Name: field, Reason: reason})
	p.e.Detail += "; " + field + ": " + reason
}

func (p *problems) err() error {
	if p.e == nil {
		return nil
	}
	return p.e
}

// oneOf checks v against allowed; "" takes def.
func oneOf[T ~string](p *problems, field, v string, def T, allowed []T) T {
	if v == "" {
		return def
	}
	if slices.Contains(allowed, T(v)) {
		return T(v)
	}
	p.add(field, "%q is not one of %v", v, allowed)
	return def
}

func checkLen(p *problems, field, v string, n int) {
	if len(v) > n {
		p.add(field, "longer than %d bytes", n)
	}
}

// resourceID maps a configured resource name, or a resource id, to the id.
func (s *Service) resourceID(p *problems, field, arg string) string {
	var names []string
	for _, r := range s.o.Resources {
		if strings.EqualFold(r.Name, arg) || r.ID == arg {
			return r.ID
		}
		names = append(names, r.Name)
	}
	p.add(field, "no resource %q (configured: %s)", arg, strings.Join(names, ", "))
	return ""
}

func (s *Service) resourceIDs(p *problems, field string, args []string) []string {
	var ids []string
	for _, a := range args {
		if id := s.resourceID(p, field, a); id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids
}

// ResourceName is the configured name of a resource id, or the id.
func (s *Service) ResourceName(id string) string {
	for _, r := range s.o.Resources {
		if r.ID == id {
			return r.Name
		}
	}
	return id
}

func truncate(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC().Truncate(time.Second)
	return &u
}

// storeError is a failed htcondordb read or write, as the API answers it.
func storeError(err error) error {
	var ie *iri.Error
	if errors.As(err, &ie) {
		return err
	}
	e := iri.Unavailable("The change could not be stored: htcondordb is unavailable.")
	e.Err = err
	return e
}

// event is the audit event of op for c.
func (s *Service) event(c Caller, op, action, subject string) audit.AppEvent {
	d := map[string]any{"Action": action, "Via": c.Surface}
	if c.RequestID != "" {
		d["RequestID"] = c.RequestID
	}
	if p := c.Principal; p != nil {
		d["Provider"], d["Issuer"], d["TokenSubject"] = p.Provider, p.Issuer, p.Subject
		if p.TestKey != "" {
			d["TestKey"] = p.TestKey
		}
	}
	return audit.AppEvent{Type: operation(op).AuditType, Actor: c.User, Peer: c.Peer, Subject: subject, Details: d}
}

// record records e with err's outcome.
func (s *Service) record(ctx context.Context, e audit.AppEvent, err error) {
	if s.o.Record == nil {
		return
	}
	e.Outcome = audit.OutcomeSuccess
	if err != nil {
		e.Outcome, e.Reason, e.Error = audit.OutcomeFailure, "store_failed", clip(err.Error())
		var ie *iri.Error
		if errors.As(err, &ie) {
			e.Error = clip(ie.Detail)
			switch ie.Status {
			case http.StatusUnprocessableEntity, http.StatusBadRequest:
				e.Reason = "invalid"
			case http.StatusNotFound:
				e.Reason = "not_found"
			}
		}
		var f *failedWith
		if errors.As(err, &f) {
			e.Reason = f.reason
		}
	}
	s.o.Record(ctx, e)
}

// Denied records an operation refused because the caller is not an
// administrator.
func (s *Service) Denied(ctx context.Context, c Caller, op string) {
	if s.o.Record == nil {
		return
	}
	e := s.event(c, op, op[strings.LastIndexByte(op, '.')+1:], "")
	e.Outcome, e.Reason = audit.OutcomeDenied, "not_admin"
	s.o.Record(ctx, e)
}

func clip(s string) string {
	if len(s) > 512 {
		return s[:512]
	}
	return s
}

func (s *Service) changed() {
	if s.o.OnChange != nil {
		s.o.OnChange()
	}
}

// ---- incidents and events ----

// IncidentInput opens an incident. Empty strings take the defaults.
type IncidentInput struct {
	Name, Description string
	// Type: planned, unplanned (default) or reservation.
	Type string
	// Status of the affected resources: down (default), degraded, up or
	// unknown.
	Status string
	// Resolution: pending or unresolved. Default: pending for a planned
	// incident that starts later, else unresolved.
	Resolution string
	// Start defaults to now; End to open-ended.
	Start, End *time.Time
	// Resources are configured names or ids; at least one.
	Resources []string
}

// statusEvents is one event per resource of in, recording its status at t.
func statusEvents(in store.Incident, t time.Time, what string) []store.Event {
	evs := make([]store.Event, 0, len(in.ResourceIDs))
	for _, r := range in.ResourceIDs {
		evs = append(evs, store.Event{
			ID:           uuid.NewString(),
			Name:         in.Name,
			Description:  what,
			Status:       in.Status,
			OccurredAt:   t,
			LastModified: t,
			ResourceID:   r,
			IncidentID:   in.ID,
		})
	}
	return evs
}

// OpenIncident opens an incident and records an event for each affected
// resource at its start.
func (s *Service) OpenIncident(ctx context.Context, c Caller, in IncidentInput) (store.Incident, error) {
	inc, err := s.openIncident(in)
	var evs []store.Event
	if err == nil {
		evs = statusEvents(inc, inc.Start, "Incident opened: "+string(inc.Status))
		err = s.writeIncident(ctx, inc, evs)
	}
	s.recordIncident(ctx, c, OpOpenIncident, "open", inc, err, len(evs))
	if err != nil {
		return store.Incident{}, err
	}
	return inc, nil
}

func (s *Service) openIncident(in IncidentInput) (store.Incident, error) {
	now := s.now()
	var p problems
	inc := store.Incident{ID: uuid.NewString(), Name: strings.TrimSpace(store.CleanText(in.Name)), Description: store.CleanText(in.Description), LastModified: now, Start: now}
	if inc.Name == "" {
		p.add("name", "is required")
	}
	checkLen(&p, "name", inc.Name, maxName)
	checkLen(&p, "description", inc.Description, maxDescription)
	inc.Type = oneOf(&p, "type", in.Type, api.Unplanned, store.Types)
	inc.Status = oneOf(&p, "status", in.Status, api.Down, store.Statuses)
	if in.Start != nil {
		inc.Start = *truncate(in.Start)
	}
	inc.End = truncate(in.End)
	if inc.End != nil && inc.End.Before(inc.Start) {
		p.add("end", "is before the start")
	}
	def := api.ResolutionUnresolved
	if inc.Type == api.Planned && inc.Start.After(now) {
		def = api.ResolutionPending
	}
	inc.Resolution = oneOf(&p, "resolution", in.Resolution, def, []api.Resolution{api.ResolutionPending, api.ResolutionUnresolved})
	if len(in.Resources) == 0 {
		p.add("resources", "at least one resource is required")
	}
	inc.ResourceIDs = s.resourceIDs(&p, "resources", in.Resources)
	return inc, p.err()
}

// IncidentChange changes an incident; nil fields stay as they are.
type IncidentChange struct {
	Name, Description, Type, Resolution *string
	// Status is the new status of the affected resources; a change
	// records an event for each.
	Status *string
	Start  *time.Time
	// SetEnd changes the end to End (nil: open-ended).
	SetEnd bool
	End    *time.Time
	// Resources replaces the list when not nil.
	Resources []string
}

// UpdateIncident changes an incident. A resolution that closes it
// (completed, cancelled) is ResolveIncident's.
func (s *Service) UpdateIncident(ctx context.Context, c Caller, id string, ch IncidentChange) (store.Incident, error) {
	inc, err := s.incident(ctx, id)
	var evs []store.Event
	if err == nil {
		evs, err = s.updateIncident(&inc, ch)
	}
	if err == nil {
		err = s.writeIncident(ctx, inc, evs)
	}
	if inc.ID == "" {
		inc.ID = id
	}
	s.recordIncident(ctx, c, OpUpdateIncident, "update", inc, err, len(evs))
	if err != nil {
		return store.Incident{}, err
	}
	return inc, nil
}

func (s *Service) updateIncident(inc *store.Incident, ch IncidentChange) ([]store.Event, error) {
	now := s.now()
	var p problems
	if ch.Name != nil {
		if inc.Name = strings.TrimSpace(store.CleanText(*ch.Name)); inc.Name == "" {
			p.add("name", "may not be empty")
		}
		checkLen(&p, "name", inc.Name, maxName)
	}
	if ch.Description != nil {
		inc.Description = store.CleanText(*ch.Description)
		checkLen(&p, "description", inc.Description, maxDescription)
	}
	if ch.Type != nil {
		inc.Type = oneOf(&p, "type", *ch.Type, inc.Type, store.Types)
	}
	statusChanged := false
	if ch.Status != nil {
		st := oneOf(&p, "status", *ch.Status, inc.Status, store.Statuses)
		statusChanged = st != inc.Status
		inc.Status = st
	}
	if ch.Resolution != nil {
		allowed := []api.Resolution{api.ResolutionPending, api.ResolutionUnresolved, api.ResolutionExtended}
		if *ch.Resolution != "" && !slices.Contains(allowed, api.Resolution(*ch.Resolution)) {
			p.add("resolution", "%q is not one of %v (use resolve to close an incident)", *ch.Resolution, allowed)
		} else if *ch.Resolution != "" {
			inc.Resolution = api.Resolution(*ch.Resolution)
		}
	}
	if ch.Start != nil {
		inc.Start = *truncate(ch.Start)
	}
	if ch.SetEnd {
		inc.End = truncate(ch.End)
	}
	if inc.End != nil && inc.End.Before(inc.Start) {
		p.add("end", "is before the start")
	}
	if ch.Resources != nil {
		if len(ch.Resources) == 0 {
			p.add("resources", "at least one resource is required")
		}
		inc.ResourceIDs = s.resourceIDs(&p, "resources", ch.Resources)
	}
	if err := p.err(); err != nil {
		return nil, err
	}
	inc.LastModified = now
	if !statusChanged {
		return nil, nil
	}
	at := now
	if inc.Start.After(at) {
		at = inc.Start
	}
	return statusEvents(*inc, at, "Status changed to "+string(inc.Status)), nil
}

// Resolution closes an incident. Empty strings take the defaults.
type Resolution struct {
	// Resolution: completed (default) or cancelled.
	Resolution string
	// Status of the resources once resolved: up (default), degraded, down
	// or unknown.
	Status string
	// End defaults to now (and is never before the start).
	End *time.Time
}

// ResolveIncident closes an incident and records each resource's status
// at its end.
func (s *Service) ResolveIncident(ctx context.Context, c Caller, id string, r Resolution) (store.Incident, error) {
	inc, err := s.incident(ctx, id)
	var evs []store.Event
	if err == nil {
		evs, err = s.resolveIncident(&inc, r)
	}
	if err == nil {
		err = s.writeIncident(ctx, inc, evs)
	}
	if inc.ID == "" {
		inc.ID = id
	}
	s.recordIncident(ctx, c, OpResolveIncident, "resolve", inc, err, len(evs))
	if err != nil {
		return store.Incident{}, err
	}
	return inc, nil
}

func (s *Service) resolveIncident(inc *store.Incident, r Resolution) ([]store.Event, error) {
	now := s.now()
	var p problems
	inc.Resolution = oneOf(&p, "resolution", r.Resolution, api.ResolutionCompleted, []api.Resolution{api.ResolutionCompleted, api.ResolutionCancelled})
	inc.Status = oneOf(&p, "status", r.Status, api.Up, store.Statuses)
	if err := p.err(); err != nil {
		return nil, err
	}
	end := now
	if r.End != nil {
		end = *truncate(r.End)
	}
	if end.Before(inc.Start) {
		end = inc.Start
	}
	inc.End = &end
	inc.LastModified = now
	return statusEvents(*inc, end, "Incident resolved ("+string(inc.Resolution)+"): "+string(inc.Status)), nil
}

func (s *Service) incident(ctx context.Context, id string) (store.Incident, error) {
	if id == "" {
		return store.Incident{}, iri.Unprocessable("incident", "an incident id is required")
	}
	inc, err := s.o.Store.Incident(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return store.Incident{}, iri.NotFound("Incident %q not found.", id)
	}
	if err != nil {
		return store.Incident{}, storeError(err)
	}
	return inc, nil
}

// writeIncident stores the incident, then its events.
func (s *Service) writeIncident(ctx context.Context, inc store.Incident, evs []store.Event) error {
	if err := s.o.Store.PutIncident(ctx, inc); err != nil {
		return storeError(err)
	}
	if err := s.o.Store.PutEvents(ctx, evs...); err != nil {
		e := iri.Unavailable("Incident %s was stored, but its events were not: htcondordb is unavailable.", inc.ID)
		e.Err = err
		return &failedWith{error: e, reason: "events_not_stored"}
	}
	s.changed()
	return nil
}

// failedWith carries the audit reason of a failure.
type failedWith struct {
	error
	reason string
}

func (f *failedWith) Unwrap() error { return f.error }

func (s *Service) recordIncident(ctx context.Context, c Caller, op, action string, inc store.Incident, err error, events int) {
	subject := inc.ID
	if err != nil && op == OpOpenIncident {
		subject = "" // nothing was opened
	}
	e := s.event(c, op, action, subject)
	e.Details["Status"], e.Details["Resolution"] = string(inc.Status), string(inc.Resolution)
	e.Details["Resources"] = strings.Join(inc.ResourceIDs, ",")
	e.Details["Events"] = int64(events)
	s.record(ctx, e, err)
}

// EventInput records a resource's status change. Empty strings take the
// defaults.
type EventInput struct {
	// Resource is a configured name or id. Required.
	Resource string
	// Status: up, degraded, down or unknown. Required.
	Status string
	// Incident is the incident the event belongs to, if any.
	Incident string
	// Name defaults to the incident's name.
	Name, Description string
	// At defaults to now.
	At *time.Time
}

// AddEvent records an event.
func (s *Service) AddEvent(ctx context.Context, c Caller, in EventInput) (store.Event, error) {
	ev, err := s.newEvent(ctx, in)
	if err == nil {
		if err = s.o.Store.PutEvents(ctx, ev); err != nil {
			err = storeError(err)
		} else {
			s.changed()
		}
	}
	e := s.event(c, OpAddEvent, "add", ev.ID)
	e.Details["Resource"], e.Details["Status"], e.Details["Incident"] = ev.ResourceID, string(ev.Status), ev.IncidentID
	s.record(ctx, e, err)
	if err != nil {
		return store.Event{}, err
	}
	return ev, nil
}

func (s *Service) newEvent(ctx context.Context, in EventInput) (store.Event, error) {
	now := s.now()
	var p problems
	ev := store.Event{ID: uuid.NewString(), Name: strings.TrimSpace(store.CleanText(in.Name)), Description: store.CleanText(in.Description), LastModified: now, OccurredAt: now, IncidentID: in.Incident}
	checkLen(&p, "name", ev.Name, maxName)
	checkLen(&p, "description", ev.Description, maxDescription)
	if in.Resource == "" {
		p.add("resource", "is required")
	} else {
		ev.ResourceID = s.resourceID(&p, "resource", in.Resource)
	}
	if in.Status == "" {
		p.add("status", "is required")
	} else {
		ev.Status = oneOf(&p, "status", in.Status, "", store.Statuses)
	}
	if in.At != nil {
		ev.OccurredAt = *truncate(in.At)
	}
	if err := p.err(); err != nil {
		return ev, err
	}
	if ev.IncidentID != "" {
		inc, err := s.incident(ctx, ev.IncidentID)
		if err != nil {
			return ev, err
		}
		if ev.Name == "" {
			ev.Name = inc.Name
		}
	}
	return ev, nil
}

// ---- resource status overrides ----

// SetResourceStatus fixes a resource's current status until it is
// cleared.
func (s *Service) SetResourceStatus(ctx context.Context, c Caller, resource, status, reason string) (store.Override, error) {
	var p problems
	o := store.Override{Reason: store.CleanText(reason), Since: s.now(), SetBy: c.User}
	o.ResourceID = s.resourceID(&p, "resource", resource)
	if status == "" {
		p.add("status", "is required")
	} else {
		o.Status = oneOf(&p, "status", status, "", store.Statuses)
	}
	checkLen(&p, "reason", reason, maxDescription)
	err := p.err()
	if err == nil {
		if err = s.o.Store.PutOverride(ctx, o); err != nil {
			err = storeError(err)
		} else {
			s.update(func(st *store.ServiceState) {
				st.Overrides = slices.DeleteFunc(st.Overrides, func(x store.Override) bool { return x.ResourceID == o.ResourceID })
				st.Overrides = append(st.Overrides, o)
			})
			s.changed()
		}
	}
	e := s.event(c, OpSetResourceStatus, "set", o.ResourceID)
	e.Details["Status"] = string(o.Status)
	s.record(ctx, e, err)
	if err != nil {
		return store.Override{}, err
	}
	return o, nil
}

// ClearResourceStatus removes a resource's override; it returns the
// resource's id.
func (s *Service) ClearResourceStatus(ctx context.Context, c Caller, resource string) (string, error) {
	var p problems
	id := s.resourceID(&p, "resource", resource)
	err := p.err()
	if err == nil {
		if err = s.o.Store.DeleteOverride(ctx, id); err != nil {
			err = storeError(err)
		} else {
			s.update(func(st *store.ServiceState) {
				st.Overrides = slices.DeleteFunc(st.Overrides, func(x store.Override) bool { return x.ResourceID == id })
			})
			s.changed()
		}
	}
	s.record(ctx, s.event(c, OpClearResourceStatus, "clear", id), err)
	if err != nil {
		return "", err
	}
	return id, nil
}
