package admin

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/htcondor/golang-htcondor/audit"

	"github.com/bbockelm/htcondor-iri/api"
	"github.com/bbockelm/htcondor-iri/iri"
	"github.com/bbockelm/htcondor-iri/principal"
	"github.com/bbockelm/htcondor-iri/store"
)

// tokens accepts "<user>-token" as <user>, and "<user>-session" as a web
// session token of <user>.
type tokens struct{}

func (tokens) Authenticate(_ context.Context, bearer string) (principal.Principal, error) {
	if u, ok := strings.CutSuffix(bearer, "-token"); ok && u != "" {
		return principal.Principal{LocalUser: u, Provider: "test", Issuer: "https://issuer.example.com", Subject: u + "-sub"}, nil
	}
	if u, ok := strings.CutSuffix(bearer, "-testkey"); ok && u != "" {
		return principal.Principal{LocalUser: u, Provider: "test", Issuer: "https://issuer.example.com", Subject: u, TestKey: "iri-test-0123"}, nil
	}
	if u, ok := strings.CutSuffix(bearer, "-session"); ok && u != "" {
		return principal.Principal{LocalUser: u, Provider: "web", Session: "abcd"}, nil
	}
	return principal.Principal{}, errors.New("bad token")
}

// compute accepts every submit.
type compute struct{ iri.Compute }

func (compute) Submit(context.Context, principal.Principal, string, api.JobSpec, string) (iri.JobResult, error) {
	return iri.JobResult{Job: api.Job{Id: "1.0"}}, nil
}

func (compute) List(context.Context, principal.Principal, string, iri.JobQuery, iri.Page, map[string]any) ([]api.Job, error) {
	return []api.Job{}, nil
}

const (
	computeID = "11111111-1111-5111-8111-111111111111"
	siteID    = "33333333-3333-5333-8333-333333333333"
)

type restEnv struct {
	*fixture
	h http.Handler
}

func newREST(t *testing.T) *restEnv {
	t.Helper()
	f := newFixture(t, nil)
	f.svc.o.Resources = append(f.svc.o.Resources, Resource{ID: computeID, Name: "cluster", Kind: "compute"})
	h := iri.New(iri.Deps{
		Catalog: iri.Catalog{
			Facility: iri.FacilityInfo{ID: "fac", Name: "Test", ShortName: "test"},
			Sites:    []iri.SiteInfo{{ID: siteID, Name: "Site"}},
			Resources: []iri.ResourceInfo{{ID: computeID, Name: "cluster", Group: "compute", Type: iri.TypeComputeSystem,
				Kind: iri.KindCompute, SiteID: siteID}},
		},
		Authenticators: []principal.Authenticator{tokens{}},
		Compute:        compute{},
		Extensions:     f.svc.Extensions(),
		Admins:         func(p principal.Principal) bool { return IsAdmin([]string{"ops"}, p) },
		WriteGate:      f.svc.WriteGate,
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	return &restEnv{fixture: f, h: h}
}

type answer struct {
	code   int
	header http.Header
	body   string
}

func (a answer) json(t *testing.T) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(a.body), &m); err != nil {
		t.Fatalf("not JSON: %s", a.body)
	}
	return m
}

func (e *restEnv) do(method, path, token, body string) answer {
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	r := httptest.NewRequest(method, path, rd)
	r.RemoteAddr = "192.0.2.7:4000"
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, r)
	return answer{rec.Code, rec.Header(), rec.Body.String()}
}

// concrete fills an operation's path parameters.
func concrete(path, incident string) string {
	return regexp.MustCompile(`\{[^}]+\}`).ReplaceAllStringFunc(path, func(p string) string {
		if p == "{incident_id}" {
			return incident
		}
		return "pool"
	})
}

// bodies are a valid body for each operation.
var bodies = map[string]string{
	OpSetMode:             `{"mode":"read-only","message":"upgrade"}`,
	OpOpenIncident:        `{"name":"Outage","resources":["pool"]}`,
	OpUpdateIncident:      `{"status":"degraded"}`,
	OpResolveIncident:     ``,
	OpAddEvent:            `{"resource":"pool","status":"up"}`,
	OpSetResourceStatus:   `{"status":"down","reason":"drain"}`,
	OpClearResourceStatus: ``,
	OpLinkIdentity:        `{"user":"alice","provider":"cilogon","subject":"sub-1"}`,
	OpUnlinkIdentity:      ``,
}

// TestRESTAuthorization: every admin operation answers 401 without a
// token, 403 (recorded) to a non-admin's token or session token, and
// succeeds for an admin's, recorded with the surface.
func TestRESTAuthorization(t *testing.T) {
	e := newREST(t)
	inc, err := e.svc.OpenIncident(ctx, cli, IncidentInput{Name: "x", Resources: []string{"pool"}})
	if err != nil {
		t.Fatal(err)
	}
	checks := 0
	// Two links for the administrators' two unlinks.
	var linkIDs []string
	for _, sub := range []string{"sub-a", "sub-b"} {
		l, err := e.svc.LinkIdentity(ctx, cli, LinkInput{User: "bob", Provider: "cilogon", Subject: sub})
		if err != nil {
			t.Fatal(err)
		}
		linkIDs = append(linkIDs, l.ID)
	}
	for _, op := range Operations {
		path := concrete(op.Path, inc.ID)
		body := bodies[op.Name]
		if a := e.do(op.Method, path, "", body); a.code != http.StatusUnauthorized {
			t.Errorf("%s without a token: %d %s", op.Name, a.code, a.body)
		}
		for _, tok := range []string{"alice-token", "alice-session", "ops-testkey"} {
			n := len(e.j.all())
			a := e.do(op.Method, path, tok, body)
			if a.code != http.StatusForbidden {
				t.Errorf("%s as %s: %d %s", op.Name, tok, a.code, a.body)
			}
			evs := e.j.all()
			want := strings.TrimSuffix(strings.TrimSuffix(strings.TrimSuffix(tok, "-token"), "-session"), "-testkey")
			if len(evs) != n+1 || evs[n].Outcome != audit.OutcomeDenied || evs[n].Type != op.AuditType || evs[n].Actor != want ||
				(tok == "ops-testkey") != (evs[n].Details["TestKey"] == "iri-test-0123") {
				t.Errorf("%s as %s: refusal recorded as %+v", op.Name, tok, evs[n:])
			}
		}
		for i, tok := range []string{"ops-token", "ops-session"} {
			if op.Name == OpUnlinkIdentity {
				path = AdminPrefix + "/identities/" + linkIDs[i]
			}
			a := e.do(op.Method, path, tok, body)
			want := http.StatusOK
			if op.Name == OpOpenIncident || op.Name == OpAddEvent || op.Name == OpLinkIdentity {
				want = http.StatusCreated
			}
			if a.code != want {
				t.Errorf("%s as %s: %d %s", op.Name, tok, a.code, a.body)
				continue
			}
			ev := e.j.last(t)
			via := SurfaceAPI
			if strings.HasSuffix(tok, "-session") {
				via = SurfaceWeb
			}
			surface := ev.Details["Via"]
			if op.AuditType == AuditLinked || op.AuditType == AuditUnlinked {
				// Via is how the identity was proved; Surface the surface.
				surface = ev.Details["Surface"]
			}
			if ev.Outcome != audit.OutcomeSuccess || ev.Type != op.AuditType || ev.Actor != "ops" || surface != via || ev.Peer != "192.0.2.7:4000" || ev.Details["RequestID"] == "" {
				t.Errorf("%s as %s: recorded %+v", op.Name, tok, ev)
			}
			checks++
		}
	}
	if checks != 2*len(Operations) {
		t.Errorf("%d successful calls, want %d", checks, 2*len(Operations))
	}
}

func TestRESTBodies(t *testing.T) {
	e := newREST(t)
	cases := []struct {
		name, method, path, body string
		code                     int
		want                     string
	}{
		{"not JSON", "POST", AdminPrefix + "/incidents", `{"name":`, 400, "not valid JSON"},
		{"no body", "POST", AdminPrefix + "/incidents", ``, 400, "body is required"},
		{"unknown field", "POST", AdminPrefix + "/incidents", `{"name":"x","resources":["pool"],"color":"red"}`, 422, "color"},
		{"wrong type", "POST", AdminPrefix + "/incidents", `{"name":7,"resources":["pool"]}`, 422, "name"},
		{"validation", "POST", AdminPrefix + "/incidents", `{"name":"x","resources":["nope"]}`, 422, `no resource \"nope\"`},
		{"two values", "PUT", AdminPrefix + "/mode", `{"mode":"normal"} {}`, 400, "more than one"},
		{"bad time", "PUT", AdminPrefix + "/mode", `{"mode":"read-only","until":"tomorrow"}`, 400, "not valid JSON"},
		{"unknown incident", "PATCH", AdminPrefix + "/incidents/nope", `{"status":"up"}`, 404, "not found"},
		{"unknown resource", "PUT", AdminPrefix + "/resources/nope/status", `{"status":"up"}`, 422, "resource"},
	}
	for _, c := range cases {
		n := len(e.j.all())
		a := e.do(c.method, c.path, "ops-token", c.body)
		// Every refused body is audited once, as a failure.
		if evs := e.j.all(); len(evs) != n+1 || evs[n].Outcome != audit.OutcomeFailure || evs[n].Actor != "ops" {
			t.Errorf("%s: audited %+v", c.name, evs[n:])
		}
		if a.code != c.code || !strings.Contains(a.body, c.want) || a.header.Get("Content-Type") != "application/problem+json" {
			t.Errorf("%s: %d %s, want %d with %q", c.name, a.code, a.body, c.code, c.want)
		}
	}

	// A PATCH with "end": null makes the incident open-ended; without
	// "end" it is kept.
	a := e.do("POST", AdminPrefix+"/incidents", "ops-token", `{"name":"x","resources":["pool"],"end":"2027-01-01T00:00:00Z"}`)
	id, _ := a.json(t)["id"].(string)
	if a.code != 201 || id == "" {
		t.Fatalf("open: %d %s", a.code, a.body)
	}
	if a := e.do("PATCH", AdminPrefix+"/incidents/"+id, "ops-token", `{"name":"y"}`); a.json(t)["end"] == nil {
		t.Errorf("PATCH without end dropped it: %s", a.body)
	}
	if a := e.do("PATCH", AdminPrefix+"/incidents/"+id, "ops-token", `{"end":null}`); a.code != 200 || a.json(t)["end"] != nil {
		t.Errorf("PATCH end null: %d %s", a.code, a.body)
	}
	if a := e.do("POST", AdminPrefix+"/incidents/"+id+"/resolve", "ops-token", `{"resolution":"cancelled"}`); a.code != 200 || a.json(t)["resolution"] != "cancelled" {
		t.Errorf("resolve: %d %s", a.code, a.body)
	}
}

// TestRESTModeGate: in read-only mode every write answers 503 with
// Retry-After while reads and the admin operations work; the public read
// shows the mode without naming who set it.
func TestRESTModeGate(t *testing.T) {
	e := newREST(t)
	submit := "/api/v2/compute/job/" + computeID
	job := `{"executable":"/bin/true"}`
	if a := e.do("POST", submit, "alice-token", job); a.code != 200 {
		t.Fatalf("submit in normal mode: %d %s", a.code, a.body)
	}
	if a := e.do("PUT", AdminPrefix+"/mode", "ops-token", `{"mode":"read-only","message":"Moving the spool","until":"2026-12-01T13:00:00Z"}`); a.code != 200 {
		t.Fatalf("set read-only: %d %s", a.code, a.body)
	}
	a := e.do("POST", submit, "alice-token", job)
	if a.code != 503 || a.header.Get("Retry-After") != "3600" || !strings.Contains(a.json(t)["detail"].(string), "read-only: Moving the spool") ||
		!strings.HasSuffix(a.json(t)["type"].(string), "/problems/service-unavailable") {
		t.Errorf("submit in read-only: %d %v %s", a.code, a.header, a.body)
	}
	for _, read := range []string{"/api/v2/account/whoami", "/api/v2/status/resources"} {
		if a := e.do("GET", read, "alice-token", ""); a.code != 200 {
			t.Errorf("read %s in read-only: %d %s", read, a.code, a.body)
		}
	}
	pub := e.do("GET", ServicePath, "", "")
	m := pub.json(t)
	if pub.code != 200 || m["mode"] != "read-only" || m["message"] != "Moving the spool" || m["until"] != "2026-12-01T13:00:00Z" || strings.Contains(pub.body, "ops") {
		t.Errorf("public view: %d %s", pub.code, pub.body)
	}
	if a := e.do("PUT", AdminPrefix+"/mode", "ops-token", `{"mode":"normal"}`); a.code != 200 || a.json(t)["mode"] != "normal" {
		t.Fatalf("resume: %d %s", a.code, a.body)
	}
	if a := e.do("POST", submit, "alice-token", job); a.code != 200 {
		t.Errorf("submit after resume: %d %s", a.code, a.body)
	}
	st, _ := e.st.ServiceState(ctx)
	if st.Mode.Mode != store.ModeNormal || st.Mode.SetBy != "ops" {
		t.Errorf("stored %+v", st.Mode)
	}
}

func TestRESTDocument(t *testing.T) {
	e := newREST(t)
	a := e.do("GET", "/openapi.json", "", "")
	var doc map[string]any
	if err := json.Unmarshal([]byte(a.body), &doc); err != nil {
		t.Fatal(err)
	}
	paths := doc["paths"].(map[string]any)
	var ids []string
	for _, item := range paths {
		for _, raw := range item.(map[string]any) {
			op, _ := raw.(map[string]any)
			if tags, _ := op["tags"].([]any); len(tags) == 1 && tags[0] == iri.ExtensionTag {
				ids = append(ids, op["operationId"].(string))
			}
		}
	}
	want := []string{"x-htcondor-getService", "x-htcondor-listIdentities"}
	for _, o := range Operations {
		want = append(want, o.ID)
	}
	slices.Sort(ids)
	slices.Sort(want)
	if !slices.Equal(ids, want) {
		t.Errorf("extensions in the document %v, want %v", ids, want)
	}
}

func TestIsAdmin(t *testing.T) {
	admins := []string{"ops", "alice"}
	for _, c := range []struct {
		p    principal.Principal
		want bool
	}{
		{principal.Principal{LocalUser: "ops"}, true},
		{principal.Principal{LocalUser: "ops", Session: "abcd"}, true},
		{principal.Principal{LocalUser: "bob"}, false},
		{principal.Principal{LocalUser: "ops", TestKey: "iri-test-1"}, false},
		{principal.Principal{}, false},
	} {
		if got := IsAdmin(admins, c.p); got != c.want {
			t.Errorf("IsAdmin(%+v) = %v", c.p, got)
		}
	}
	if IsAdmin(nil, principal.Principal{LocalUser: "ops"}) {
		t.Error("an empty list admits someone")
	}
}

// TestIdentityListRefused: a non-administrator's list of links is 403 and
// recorded as app.iri.identity.list, denied.
func TestIdentityListRefused(t *testing.T) {
	e := newREST(t)
	n := len(e.j.all())
	if a := e.do("GET", IdentitiesPath, "alice-token", ""); a.code != http.StatusForbidden {
		t.Fatalf("list as alice: %d %s", a.code, a.body)
	}
	evs := e.j.all()
	if len(evs) != n+1 || evs[n].Type != "app.iri.identity.list" || evs[n].Outcome != audit.OutcomeDenied || evs[n].Actor != "alice" {
		t.Errorf("recorded %+v", evs[n:])
	}
	if a := e.do("GET", IdentitiesPath, "ops-token", ""); a.code != http.StatusOK {
		t.Errorf("list as ops: %d %s", a.code, a.body)
	}
}
