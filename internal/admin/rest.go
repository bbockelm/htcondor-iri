package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/bbockelm/htcondor-iri/iri"
	"github.com/bbockelm/htcondor-iri/principal"
	"github.com/bbockelm/htcondor-iri/store"
)

// View is the public view of the mode and the overrides: what
// GET /api/v2/x-htcondor/service answers. It names no account.
type View struct {
	Mode    string     `json:"mode"`
	Message string     `json:"message"`
	Until   *time.Time `json:"until"`
	// Since is when the mode was set; null for a mode never set.
	Since      *time.Time     `json:"since"`
	IncidentID string         `json:"incident_id,omitempty"`
	Overrides  []OverrideView `json:"resource_status_overrides"`
}

// OverrideView is one override in View.
type OverrideView struct {
	ResourceID   string    `json:"resource_id"`
	ResourceName string    `json:"resource_name"`
	Status       string    `json:"status"`
	Reason       string    `json:"reason"`
	Since        time.Time `json:"since"`
}

// View returns the public view of st.
func (s *Service) View(st store.ServiceState) View {
	v := View{Mode: st.Mode.Mode, Message: st.Mode.Message, Until: st.Mode.Until, IncidentID: st.Mode.IncidentID, Overrides: []OverrideView{}}
	if v.Mode == "" {
		v.Mode = store.ModeNormal
	}
	if !st.Mode.Since.IsZero() && st.Mode.Since.Unix() > 0 {
		t := st.Mode.Since
		v.Since = &t
	}
	for _, o := range st.Overrides {
		v.Overrides = append(v.Overrides, OverrideView{
			ResourceID: o.ResourceID, ResourceName: s.ResourceName(o.ResourceID), Status: string(o.Status), Reason: o.Reason, Since: o.Since,
		})
	}
	return v
}

// maxBody bounds an admin request body.
const maxBody = 64 << 10

// decode reads r's JSON body into v. An empty body is {} when empty is
// true. Unknown fields are refused.
func decode(r *http.Request, v any, empty bool) error {
	b, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil {
		return iri.BadRequest("The body cannot be read: %v", err)
	}
	if len(b) > maxBody {
		return iri.Unprocessable("body", "larger than 64 KiB")
	}
	if len(bytes.TrimSpace(b)) == 0 {
		if empty {
			return nil
		}
		return iri.BadRequest("A JSON body is required.")
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		var te *json.UnmarshalTypeError
		if errors.As(err, &te) && te.Field != "" {
			return iri.Unprocessable(te.Field, "must be a "+te.Type.String())
		}
		if strings.HasPrefix(err.Error(), "json: unknown field ") {
			name := strings.Trim(strings.TrimPrefix(err.Error(), "json: unknown field "), `"`)
			return iri.Unprocessable(name, "is not a field of this operation")
		}
		return iri.BadRequest("The body is not valid JSON: %v", err)
	}
	if dec.More() {
		return iri.BadRequest("The body holds more than one JSON value.")
	}
	return nil
}

// decode is decode for op: a body refused is recorded as op's failure,
// as a value the layer refuses is.
func (s *Service) decode(r *http.Request, op string, v any, empty bool) error {
	err := decode(r, v, empty)
	if err != nil {
		subject := r.PathValue("incident_id")
		if subject == "" {
			subject = r.PathValue("resource_id")
		}
		s.record(r.Context(), s.event(CallerFrom(r.Context()), op, op[strings.LastIndexByte(op, '.')+1:], subject), err)
	}
	return err
}

// optionalTime is a time field that may be absent, null or a time.
type optionalTime struct {
	set bool
	t   *time.Time
}

func (o *optionalTime) UnmarshalJSON(b []byte) error {
	o.set = true
	if string(b) == "null" {
		o.t = nil
		return nil
	}
	var t time.Time
	if err := json.Unmarshal(b, &t); err != nil {
		return err
	}
	o.t = &t
	return nil
}

// Request bodies.
type (
	modeBody struct {
		Mode    string     `json:"mode"`
		Message string     `json:"message"`
		Until   *time.Time `json:"until"`
	}
	incidentBody struct {
		Name        string     `json:"name"`
		Description string     `json:"description"`
		Type        string     `json:"type"`
		Status      string     `json:"status"`
		Resolution  string     `json:"resolution"`
		Start       *time.Time `json:"start"`
		End         *time.Time `json:"end"`
		Resources   []string   `json:"resources"`
	}
	incidentPatch struct {
		Name        *string      `json:"name"`
		Description *string      `json:"description"`
		Type        *string      `json:"type"`
		Status      *string      `json:"status"`
		Resolution  *string      `json:"resolution"`
		Start       *time.Time   `json:"start"`
		End         optionalTime `json:"end"`
		Resources   []string     `json:"resources"`
	}
	resolveBody struct {
		Resolution string     `json:"resolution"`
		Status     string     `json:"status"`
		End        *time.Time `json:"end"`
	}
	eventBody struct {
		Resource    string     `json:"resource"`
		Status      string     `json:"status"`
		IncidentID  string     `json:"incident_id"`
		Name        string     `json:"name"`
		Description string     `json:"description"`
		OccurredAt  *time.Time `json:"occurred_at"`
	}
	statusBody struct {
		Status string `json:"status"`
		Reason string `json:"reason"`
	}
)

// handlers are the REST handlers of the admin operations, by name.
func (s *Service) handlers() map[string]func(*http.Request) (any, error) {
	return map[string]func(*http.Request) (any, error){
		OpSetMode: func(r *http.Request) (any, error) {
			var b modeBody
			if err := s.decode(r, OpSetMode, &b, false); err != nil {
				return nil, err
			}
			if _, err := s.SetMode(r.Context(), CallerFrom(r.Context()), ModeInput(b)); err != nil {
				return nil, err
			}
			return s.View(s.State()), nil
		},
		OpOpenIncident: func(r *http.Request) (any, error) {
			var b incidentBody
			if err := s.decode(r, OpOpenIncident, &b, false); err != nil {
				return nil, err
			}
			return s.OpenIncident(r.Context(), CallerFrom(r.Context()), IncidentInput(b))
		},
		OpUpdateIncident: func(r *http.Request) (any, error) {
			var b incidentPatch
			if err := s.decode(r, OpUpdateIncident, &b, false); err != nil {
				return nil, err
			}
			ch := IncidentChange{Name: b.Name, Description: b.Description, Type: b.Type, Status: b.Status, Resolution: b.Resolution,
				Start: b.Start, SetEnd: b.End.set, End: b.End.t, Resources: b.Resources}
			return s.UpdateIncident(r.Context(), CallerFrom(r.Context()), r.PathValue("incident_id"), ch)
		},
		OpResolveIncident: func(r *http.Request) (any, error) {
			var b resolveBody
			if err := s.decode(r, OpResolveIncident, &b, true); err != nil {
				return nil, err
			}
			return s.ResolveIncident(r.Context(), CallerFrom(r.Context()), r.PathValue("incident_id"), Resolution(b))
		},
		OpAddEvent: func(r *http.Request) (any, error) {
			var b eventBody
			if err := s.decode(r, OpAddEvent, &b, false); err != nil {
				return nil, err
			}
			return s.AddEvent(r.Context(), CallerFrom(r.Context()), EventInput{
				Resource: b.Resource, Status: b.Status, Incident: b.IncidentID, Name: b.Name, Description: b.Description, At: b.OccurredAt,
			})
		},
		OpSetResourceStatus: func(r *http.Request) (any, error) {
			var b statusBody
			if err := s.decode(r, OpSetResourceStatus, &b, false); err != nil {
				return nil, err
			}
			if _, err := s.SetResourceStatus(r.Context(), CallerFrom(r.Context()), r.PathValue("resource_id"), b.Status, b.Reason); err != nil {
				return nil, err
			}
			return s.View(s.State()), nil
		},
		OpLinkIdentity: func(r *http.Request) (any, error) {
			var b LinkInput
			if err := s.decode(r, OpLinkIdentity, &b, false); err != nil {
				return nil, err
			}
			return s.LinkIdentity(r.Context(), CallerFrom(r.Context()), b)
		},
		OpUnlinkIdentity: func(r *http.Request) (any, error) {
			return s.UnlinkIdentity(r.Context(), CallerFrom(r.Context()), r.PathValue("link_id"))
		},
		OpClearResourceStatus: func(r *http.Request) (any, error) {
			if _, err := s.ClearResourceStatus(r.Context(), CallerFrom(r.Context()), r.PathValue("resource_id")); err != nil {
				return nil, err
			}
			return s.View(s.State()), nil
		},
	}
}

// statusCodes are the success statuses that are not 200.
var statusCodes = map[string]int{OpOpenIncident: http.StatusCreated, OpAddEvent: http.StatusCreated, OpLinkIdentity: http.StatusCreated}

// Extensions are the REST endpoints: the public read of the mode and
// overrides, and one admin operation per entry of Operations.
func (s *Service) Extensions() []iri.Extension {
	hs := s.handlers()
	exts := []iri.Extension{{
		ID: "x-htcondor-getService", Method: "GET", Path: ServicePath,
		Summary:     "The service mode and the resource status overrides",
		Description: "Public. The mode is normal, read-only or maintenance; in read-only and maintenance, operations that change state answer 503 with Retry-After.",
		Response:    viewSchema,
		Serve:       func(*http.Request) (any, error) { return s.View(s.State()), nil },
	}}
	exts = append(exts, s.identityExtensions()...)
	for _, op := range Operations {
		serve, ok := hs[op.Name]
		if !ok {
			panic("admin: no REST handler for " + op.Name)
		}
		name := op.Name
		exts = append(exts, iri.Extension{
			ID: op.ID, Method: op.Method, Path: op.Path, Summary: op.Summary,
			Description: "For the accounts in IRI_ADMINS. Recorded in the server's audit journal as " + op.AuditType + ".",
			Admin:       true, Write: true,
			RequestBody: requestSchemas[name], Response: responseSchemas[name], Status: statusCodes[name],
			Serve: serve,
			Refused: func(ctx context.Context, p principal.Principal) {
				c := CallerFrom(ctx)
				c.User, c.Principal = p.LocalUser, &p
				s.Denied(ctx, c, name)
			},
		})
	}
	return exts
}
