package iri

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bbockelm/htcondor-iri/api"
	"github.com/bbockelm/htcondor-iri/principal"
)

const (
	computeID = "11111111-1111-5111-8111-111111111111"
	fsID      = "22222222-2222-5222-8222-222222222222"
	siteID    = "33333333-3333-5333-8333-333333333333"
	goodToken = "good-token"
)

var lm = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

func testCatalog() Catalog {
	return Catalog{
		Facility: FacilityInfo{ID: "fac", Name: "Test Facility", ShortName: "test", SupportURI: "https://support.example.org", LastModified: lm},
		Sites:    []SiteInfo{{ID: siteID, Name: "Site", OperatingOrganization: "Org", LocalityName: "Town", LastModified: lm}},
		Resources: []ResourceInfo{
			{ID: computeID, Name: "pool", Description: "the pool", Group: "compute", Type: TypeComputeSystem, Kind: KindCompute, SiteID: siteID, LastModified: lm,
				Attributes: map[string]any{"schema_version": "1.0.0"}},
			{ID: fsID, Name: "home", Description: "homes", Group: "storage", Type: TypeStorageFilesystem, Kind: KindFilesystem, SiteID: siteID, LastModified: lm},
		},
	}
}

// fakeAuth accepts goodToken as alice.
type fakeAuth struct{}

func (fakeAuth) Authenticate(_ context.Context, bearer string) (principal.Principal, error) {
	if bearer != goodToken {
		return principal.Principal{}, errors.New("bad token")
	}
	return principal.Principal{LocalUser: "alice", Provider: "test", Issuer: "https://issuer", Subject: "sub-1"}, nil
}

// fakeCompute records the principal it was called with.
type fakeCompute struct {
	mu   sync.Mutex
	seen []principal.Principal
}

func (f *fakeCompute) record(p principal.Principal) {
	f.mu.Lock()
	f.seen = append(f.seen, p)
	f.mu.Unlock()
}

func (f *fakeCompute) Submit(_ context.Context, p principal.Principal, _ string, spec api.JobSpec, key string) (JobResult, error) {
	f.record(p)
	if spec.Resources != nil && spec.Resources.NodeCount != nil && *spec.Resources.NodeCount > 1 {
		return JobResult{}, NotImplemented("resources.node_count", "only single-node jobs")
	}
	reply := ""
	if key != "" {
		reply = "miss"
	}
	return JobResult{Job: api.Job{Id: "7.0", Status: &api.JobStatus{State: api.JobStateQueued}}, IdempotencyReply: reply}, nil
}

func (f *fakeCompute) Update(context.Context, principal.Principal, string, string, api.JobSpec, string) (JobResult, error) {
	return JobResult{}, Conflict(2*time.Second, "job is running")
}

func (f *fakeCompute) Get(_ context.Context, p principal.Principal, _, jobID string, _ JobQuery) (api.Job, error) {
	f.record(p)
	if jobID != "7.0" {
		return api.Job{}, NotFound("no job %s", jobID)
	}
	return api.Job{Id: "7.0", Status: &api.JobStatus{State: api.JobStateCompleted, ExitCode: ptr(0)}}, nil
}

func (f *fakeCompute) List(context.Context, principal.Principal, string, JobQuery, Page, map[string]any) ([]api.Job, error) {
	return nil, nil
}

func (f *fakeCompute) Cancel(context.Context, principal.Principal, string, string) error {
	return errors.New("schedd exploded with a secret message")
}

// fakeTasks supports every operation except chown.
type fakeTasks struct{ lastRequest any }

func (f *fakeTasks) Supports(op FilesystemOp) bool { return op != OpChown }

func (f *fakeTasks) Submit(_ context.Context, _ principal.Principal, _ string, op FilesystemOp, request any) (string, error) {
	if u, ok := request.(UploadRequest); ok {
		b, err := io.ReadAll(u.Content)
		if err != nil {
			return "", BadRequest("Unreadable file part: %v", err)
		}
		f.lastRequest = UploadRequest{Path: u.Path, Filename: u.Filename, Content: bytes.NewReader(b)}
	} else {
		f.lastRequest = request
	}
	return "task-" + string(op), nil
}

func (f *fakeTasks) Get(_ context.Context, _ principal.Principal, id string) (api.Task, error) {
	st := api.TaskStatusCompleted
	return api.Task{Id: id, Status: &st}, nil
}

func (f *fakeTasks) List(context.Context, principal.Principal) ([]api.Task, error) { return nil, nil }

func (f *fakeTasks) Delete(context.Context, principal.Principal, string) (string, error) {
	return "deleted", nil
}

type fakeStorage struct{}

func (fakeStorage) Locations(context.Context, principal.Principal, string, api.GetStorageLocationsParams) ([]api.StorageInstance, error) {
	return nil, nil
}

func (fakeStorage) AccessEndpoints(context.Context, principal.Principal, string, api.GetStorageAccessEndpointsParams) ([]api.AccessEndpoint, error) {
	return nil, nil
}

type fakeAccount struct{}

func (fakeAccount) Capabilities(context.Context) ([]api.Capability, error) {
	return []api.Capability{{Id: "cpu", Name: ptr("CPU"), Units: []string{"urn:doe-iri:allocation:compute:node-hours"}}}, nil
}

func (fakeAccount) Projects(context.Context, principal.Principal) ([]api.Project, error) {
	return []api.Project{{Id: "p1", Name: "Project 1", Description: "d", LastModified: lm}}, nil
}

func (fakeAccount) ProjectAllocations(context.Context, principal.Principal, string) ([]ProjectAllocation, error) {
	return []ProjectAllocation{{Allocation: api.ProjectAllocation{Id: "pa1"}, CapabilityID: "cpu"}}, nil
}

func (fakeAccount) UserAllocations(context.Context, principal.Principal, string, string) ([]api.UserAllocation, error) {
	return []api.UserAllocation{{Id: "ua1", UserId: "alice"}}, nil
}

// fakeStatus is a minimal Status.
type fakeStatus struct {
	incidents []Incident
	events    []Event
	statusErr error
}

func (f *fakeStatus) ResourceStatus(context.Context, []string) (map[string]api.Status, error) {
	if f.statusErr != nil {
		return nil, f.statusErr
	}
	return map[string]api.Status{computeID: api.Up}, nil
}

func (f *fakeStatus) Incidents(_ context.Context, p api.GetIncidentsParams) ([]Incident, error) {
	return FilterIncidents(f.incidents, p), nil
}

func (f *fakeStatus) Incident(_ context.Context, id string) (Incident, error) {
	for _, in := range f.incidents {
		if in.Incident.Id == id {
			return in, nil
		}
	}
	return Incident{}, NotFound("no incident")
}

func (f *fakeStatus) Events(_ context.Context, p api.GetEventsByIncidentParams) ([]Event, error) {
	return FilterEvents(f.events, p), nil
}

func (f *fakeStatus) Event(_ context.Context, id string) (Event, error) {
	for _, ev := range f.events {
		if ev.Event.Id == id {
			return ev, nil
		}
	}
	return Event{}, NotFound("no event")
}

func sampleStatus() *fakeStatus {
	end := lm.Add(2 * time.Hour)
	return &fakeStatus{
		incidents: []Incident{{
			Incident: api.Incident{Id: "inc1", Name: ptr("Maintenance"), Status: api.Down, Type: api.Planned,
				Resolution: api.ResolutionPending, Start: lm, End: &end, LastModified: lm},
			ResourceIDs: []string{computeID},
			EventIDs:    []string{"ev1"},
		}},
		events: []Event{
			{Event: api.Event{Id: "ev1", Status: api.Down, OccurredAt: lm, LastModified: lm}, ResourceID: computeID, IncidentID: "inc1"},
			{Event: api.Event{Id: "ev2", Status: api.Up, OccurredAt: end, LastModified: end}, ResourceID: computeID},
		},
	}
}

// logBuffer collects the access log.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

type env struct {
	t   *testing.T
	h   http.Handler
	log *logBuffer
}

// newEnv builds a handler; mutate adjusts the Deps first.
func newEnv(t *testing.T, mutate func(*Deps)) *env {
	t.Helper()
	lb := &logBuffer{}
	d := Deps{
		Catalog:        testCatalog(),
		Authenticators: []principal.Authenticator{fakeAuth{}},
		Status:         sampleStatus(),
		Logger:         slog.New(slog.NewTextHandler(lb, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}
	if mutate != nil {
		mutate(&d)
	}
	return &env{t: t, h: New(d), log: lb}
}

func allDeps(d *Deps) {
	d.Compute = &fakeCompute{}
	d.Tasks = &fakeTasks{}
	d.Storage = fakeStorage{}
	d.Account = fakeAccount{}
}

type response struct {
	code   int
	header http.Header
	body   []byte
}

func (r response) json(t *testing.T, v any) {
	t.Helper()
	if err := json.Unmarshal(r.body, v); err != nil {
		t.Fatalf("decode %s: %v", r.body, err)
	}
}

func (e *env) do(method, target, token string, body io.Reader, hdr ...string) response {
	e.t.Helper()
	req := httptest.NewRequest(method, target, body)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil && req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return response{code: rec.Code, header: rec.Header(), body: rec.Body.Bytes()}
}

func (e *env) get(target, token string) response { return e.do(http.MethodGet, target, token, nil) }

// checkProblem asserts an RFC 9457 body with the given status.
func checkProblem(t *testing.T, r response, status int) map[string]any {
	t.Helper()
	if r.code != status {
		t.Fatalf("status %d, want %d; body %s", r.code, status, r.body)
	}
	if ct := r.header.Get("Content-Type"); ct != "application/problem+json" {
		t.Errorf("content type %q", ct)
	}
	var p map[string]any
	r.json(t, &p)
	if p["status"] != float64(status) {
		t.Errorf("problem status %v", p["status"])
	}
	for _, k := range []string{"type", "instance", "title", "detail"} {
		if s, _ := p[k].(string); s == "" {
			t.Errorf("problem lacks %s: %s", k, r.body)
		}
	}
	return p
}

func TestPublicGroupsNeedNoToken(t *testing.T) {
	e := newEnv(t, nil)
	for _, path := range []string{
		"/api/v2/facility", "/api/v2/facility/sites", "/api/v2/facility/sites/" + siteID,
		"/api/v2/status/resources", "/api/v2/status/resources/" + computeID,
		"/api/v2/status/incidents", "/api/v2/status/incidents/inc1",
		"/api/v2/status/events", "/api/v2/status/events/ev1",
		"/openapi.json", "/api/v2/openapi.json",
	} {
		if r := e.get(path, ""); r.code != http.StatusOK {
			t.Errorf("GET %s = %d %s", path, r.code, r.body)
		}
	}
}

func TestSecuredOperationsNeedAToken(t *testing.T) {
	e := newEnv(t, allDeps)
	for _, tc := range []struct{ method, path string }{
		{"GET", "/api/v2/account/whoami"},
		{"GET", "/api/v2/account/projects"},
		{"GET", "/api/v2/compute/status/" + computeID + "/7.0"},
		{"POST", "/api/v2/filesystem/ls/" + fsID},
		{"GET", "/api/v2/task"},
		{"GET", "/api/v2/storage/locations/" + fsID},
	} {
		for _, token := range []string{"", "wrong"} {
			r := e.do(tc.method, tc.path, token, nil)
			checkProblem(t, r, http.StatusUnauthorized)
			if !strings.HasPrefix(r.header.Get("WWW-Authenticate"), "Bearer") {
				t.Errorf("%s %s: WWW-Authenticate %q", tc.method, tc.path, r.header.Get("WWW-Authenticate"))
			}
		}
	}
	// A malformed Authorization header is a 401 too.
	req := httptest.NewRequest("GET", "/api/v2/account/whoami", nil)
	req.Header.Set("Authorization", "Basic "+goodToken)
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("Basic auth: %d", rec.Code)
	}
}

func TestPrincipalReachesTheBackendAndTheLog(t *testing.T) {
	fc := &fakeCompute{}
	e := newEnv(t, func(d *Deps) { d.Compute = fc })
	r := e.get("/api/v2/compute/status/"+computeID+"/7.0", goodToken)
	if r.code != http.StatusOK {
		t.Fatalf("%d %s", r.code, r.body)
	}
	if len(fc.seen) != 1 || fc.seen[0].LocalUser != "alice" {
		t.Errorf("backend saw %+v", fc.seen)
	}
	r = e.get("/api/v2/account/whoami", goodToken)
	var who api.WhoAmI
	r.json(t, &who)
	if who.Username != "alice" {
		t.Errorf("whoami %s", r.body)
	}
	log := e.log.String()
	for _, want := range []string{
		"msg=access method=GET path=/api/v2/account/whoami status=200 principal=alice",
		"provider=test",
	} {
		if !strings.Contains(log, want) {
			t.Errorf("access log lacks %q:\n%s", want, log)
		}
	}
}

func TestAccessLogOneLinePerRequest(t *testing.T) {
	e := newEnv(t, nil)
	e.get("/api/v2/facility", "")
	e.get("/api/v2/account/whoami", "")
	e.get("/nope", "")
	lines := 0
	for _, l := range strings.Split(e.log.String(), "\n") {
		if strings.Contains(l, "msg=access") {
			lines++
			for _, k := range []string{"method=", "path=", "status=", "principal=", "duration_ms="} {
				if !strings.Contains(l, k) {
					t.Errorf("line lacks %s: %s", k, l)
				}
			}
		}
	}
	if lines != 3 {
		t.Errorf("%d access lines, want 3:\n%s", lines, e.log.String())
	}
	if !strings.Contains(e.log.String(), "path=/api/v2/account/whoami status=401 principal=-") {
		t.Errorf("401 not logged:\n%s", e.log.String())
	}
}

func TestNilDependenciesAnswer501(t *testing.T) {
	e := newEnv(t, func(d *Deps) { d.Status = nil })
	for _, tc := range []struct{ method, path string }{
		{"GET", "/api/v2/compute/resources"},
		{"POST", "/api/v2/compute/job/" + computeID},
		{"GET", "/api/v2/compute/status/" + computeID + "/1.0"},
		{"POST", "/api/v2/compute/status/" + computeID},
		{"PUT", "/api/v2/compute/job/" + computeID + "/1.0"},
		{"DELETE", "/api/v2/compute/cancel/" + computeID + "/1.0"},
		{"POST", "/api/v2/filesystem/resources"},
		{"POST", "/api/v2/filesystem/ls/" + fsID},
		{"POST", "/api/v2/filesystem/upload/" + fsID + "?path=/x"},
		{"GET", "/api/v2/task"},
		{"GET", "/api/v2/task/1"},
		{"DELETE", "/api/v2/task/1"},
		{"GET", "/api/v2/account/projects"},
		{"GET", "/api/v2/account/capabilities"},
		{"GET", "/api/v2/storage/locations/" + fsID},
		{"GET", "/api/v2/storage/access-endpoints/" + fsID},
		{"GET", "/api/v2/status/incidents"},
		{"GET", "/api/v2/status/events/ev1"},
	} {
		// With or without a token, and before the body is looked at.
		for _, token := range []string{"", goodToken} {
			checkProblem(t, e.do(tc.method, tc.path, token, nil), http.StatusNotImplemented)
		}
	}
	// Resources still answer, without a current status.
	var res []api.Resource
	r := e.get("/api/v2/status/resources", "")
	r.json(t, &res)
	if len(res) != 2 || res[0].CurrentStatus != nil {
		t.Errorf("resources without Status: %s", r.body)
	}
	// whoami needs only authentication.
	if r := e.get("/api/v2/account/whoami", goodToken); r.code != http.StatusOK {
		t.Errorf("whoami %d", r.code)
	}
}

func TestUnsupportedFilesystemOperation(t *testing.T) {
	e := newEnv(t, allDeps)
	checkProblem(t, e.do("POST", "/api/v2/filesystem/chown/"+fsID, goodToken, strings.NewReader(`{"path":"/x","owner":"bob"}`)), http.StatusNotImplemented)
	r := e.do("POST", "/api/v2/filesystem/chmod/"+fsID, goodToken, strings.NewReader(`{"path":"/x","mode":"755"}`))
	if r.code != http.StatusOK {
		t.Fatalf("chmod %d %s", r.code, r.body)
	}
}

func TestRouting404And405(t *testing.T) {
	e := newEnv(t, nil)
	checkProblem(t, e.get("/api/v2/nothing", ""), http.StatusNotFound)
	checkProblem(t, e.get("/", ""), http.StatusNotFound)
	r := e.do("DELETE", "/api/v2/facility", "", nil)
	checkProblem(t, r, http.StatusMethodNotAllowed)
	if allow := r.header.Get("Allow"); !strings.Contains(allow, "GET") {
		t.Errorf("Allow %q", allow)
	}
	r = e.do("POST", "/openapi.json", "", nil)
	checkProblem(t, r, http.StatusMethodNotAllowed)
}

func TestValidationErrors(t *testing.T) {
	e := newEnv(t, allDeps)
	for _, path := range []string{
		"/api/v2/facility/sites?limit=5000",
		"/api/v2/facility/sites?offset=-1",
		"/api/v2/facility?modified_since=yesterday",
		"/api/v2/status/resources?name=",
		"/api/v2/status/resources?resource_type=compute",
		"/api/v2/status/resources?current_status=sideways",
		"/api/v2/status/incidents?type=bogus",
	} {
		p := checkProblem(t, e.get(path, ""), http.StatusBadRequest)
		ip, _ := p["invalid_params"].([]any)
		if len(ip) == 0 {
			t.Errorf("%s: no invalid_params: %v", path, p)
			continue
		}
		name, _ := ip[0].(map[string]any)["name"].(string)
		if name == "" || name == "request" {
			t.Errorf("%s: unnamed parameter %v", path, ip)
		}
	}
	// A body that does not match the schema.
	p := checkProblem(t, e.do("POST", "/api/v2/compute/job/"+computeID, goodToken, strings.NewReader(`{"executable": 5}`)), http.StatusBadRequest)
	if !strings.Contains(p["detail"].(string), "executable") {
		t.Errorf("detail %q does not name the field", p["detail"])
	}
	// Not JSON at all.
	checkProblem(t, e.do("POST", "/api/v2/filesystem/ls/"+fsID, goodToken, strings.NewReader(`{`)), http.StatusBadRequest)
}

func TestBackendErrors(t *testing.T) {
	e := newEnv(t, allDeps)
	// A typed error keeps its status and names the field.
	p := checkProblem(t, e.do("POST", "/api/v2/compute/job/"+computeID, goodToken,
		strings.NewReader(`{"executable":"/bin/true","resources":{"node_count":2}}`)), http.StatusNotImplemented)
	if ip, _ := p["invalid_params"].([]any); len(ip) != 1 || ip[0].(map[string]any)["name"] != "resources.node_count" {
		t.Errorf("invalid_params %v", p["invalid_params"])
	}
	// Conflict carries Retry-After.
	r := e.do("PUT", "/api/v2/compute/job/"+computeID+"/7.0", goodToken, strings.NewReader(`{"executable":"/bin/true"}`))
	checkProblem(t, r, http.StatusConflict)
	if r.header.Get("Retry-After") != "2" {
		t.Errorf("Retry-After %q", r.header.Get("Retry-After"))
	}
	// An untyped error is a 500 that hides its text but is logged.
	r = e.do("DELETE", "/api/v2/compute/cancel/"+computeID+"/7.0", goodToken, nil)
	checkProblem(t, r, http.StatusInternalServerError)
	if strings.Contains(string(r.body), "secret") {
		t.Errorf("500 includes the cause: %s", r.body)
	}
	if !strings.Contains(e.log.String(), "secret message") {
		t.Errorf("cause not logged")
	}
	// Unknown resource ids, and ids of the wrong kind, are 404.
	checkProblem(t, e.get("/api/v2/compute/status/nope/7.0", goodToken), http.StatusNotFound)
	checkProblem(t, e.get("/api/v2/compute/status/"+fsID+"/7.0", goodToken), http.StatusNotFound)
	checkProblem(t, e.do("POST", "/api/v2/filesystem/ls/"+computeID, goodToken, strings.NewReader(`{"path":"/"}`)), http.StatusNotFound)
	checkProblem(t, e.get("/api/v2/compute/status/"+computeID+"/9.9", goodToken), http.StatusNotFound)
}

func TestSubmitAndTask(t *testing.T) {
	ft := &fakeTasks{}
	e := newEnv(t, func(d *Deps) { allDeps(d); d.Tasks = ft })
	r := e.do("POST", "/api/v2/compute/job/"+computeID, goodToken, strings.NewReader(`{"executable":"/bin/true"}`), "Idempotency-Key", "k1")
	if r.code != http.StatusOK || r.header.Get("Idempotency-Key-Reply") != "miss" {
		t.Fatalf("submit %d %q %s", r.code, r.header.Get("Idempotency-Key-Reply"), r.body)
	}
	var job struct {
		ID    string         `json:"id"`
		Links map[string]any `json:"_links"`
	}
	r.json(t, &job)
	if job.ID != "7.0" || job.Links["self"].(map[string]any)["href"] != "http://example.com/api/v2/compute/status/"+computeID+"/7.0" ||
		job.Links["iri:cancel-job"] == nil || job.Links["iri:update-job"] == nil || job.Links["service-desc"] == nil {
		t.Errorf("job %s", r.body)
	}

	r = e.do("POST", "/api/v2/filesystem/ls/"+fsID, goodToken, strings.NewReader(`{"path":"/home/alice"}`))
	if r.code != http.StatusOK {
		t.Fatalf("ls %d %s", r.code, r.body)
	}
	var ts api.TaskSubmitResponse
	r.json(t, &ts)
	if ts.TaskId != "task-ls" || ts.TaskUri == nil || *ts.TaskUri != "http://example.com/api/v2/task/task-ls" {
		t.Errorf("task submit %s", r.body)
	}
	if req, ok := ft.lastRequest.(api.PostLsRequest); !ok || req.Path != "/home/alice" {
		t.Errorf("backend got %#v", ft.lastRequest)
	}
	if r := e.do("POST", "/api/v2/filesystem/mkdir/"+fsID, goodToken, strings.NewReader(`{"path":"/x"}`)); r.code != http.StatusCreated {
		t.Errorf("mkdir %d", r.code)
	}

	// Upload streams the file part.
	var body bytes.Buffer
	body.WriteString("--b\r\nContent-Disposition: form-data; name=\"file\"; filename=\"a.txt\"\r\n\r\nhello\r\n--b--\r\n")
	r = e.do("POST", "/api/v2/filesystem/upload/"+fsID+"?path=/home/alice/a.txt", goodToken, &body, "Content-Type", "multipart/form-data; boundary=b")
	if r.code != http.StatusOK {
		t.Fatalf("upload %d %s", r.code, r.body)
	}
	up, ok := ft.lastRequest.(UploadRequest)
	if !ok || up.Path != "/home/alice/a.txt" || up.Filename != "a.txt" {
		t.Fatalf("upload request %#v", ft.lastRequest)
	}
	if b, _ := io.ReadAll(up.Content); string(b) != "hello" {
		t.Errorf("upload content %q", b)
	}

	r = e.get("/api/v2/task/task-ls", goodToken)
	var task map[string]any
	r.json(t, &task)
	if task["id"] != "task-ls" || task["_links"] == nil {
		t.Errorf("task %s", r.body)
	}
}

func TestAccountRendering(t *testing.T) {
	e := newEnv(t, allDeps)
	var caps []api.Capability
	e.get("/api/v2/account/capabilities", goodToken).json(t, &caps)
	if len(caps) != 1 || caps[0].SelfUri == nil || *caps[0].SelfUri != "http://example.com/api/v2/account/capabilities/cpu" {
		t.Errorf("capabilities %+v", caps)
	}
	for _, path := range []string{"/api/v2/account/capabilities", "/api/v2/account/capabilities/cpu"} {
		var raw any
		e.get(path, goodToken).json(t, &raw)
		c, ok := raw.(map[string]any)
		if l, isList := raw.([]any); isList && len(l) == 1 {
			c, ok = l[0].(map[string]any)
		}
		if !ok {
			t.Fatalf("%s: %v", path, raw)
		}
		links, _ := c["_links"].(map[string]any)
		self, _ := links["self"].(map[string]any)
		if self["href"] != "http://example.com/api/v2/account/capabilities/cpu" || self["profile"] != ProfileCapability {
			t.Errorf("%s: _links %v", path, c["_links"])
		}
	}
	var pa api.ProjectAllocation
	e.get("/api/v2/account/projects/p1/project_allocations/pa1", goodToken).json(t, &pa)
	if pa.ProjectUri == nil || *pa.ProjectUri != "http://example.com/api/v2/account/projects/p1" ||
		pa.CapabilityUri == nil || *pa.CapabilityUri != "http://example.com/api/v2/account/capabilities/cpu" {
		t.Errorf("allocation %+v", pa)
	}
	checkProblem(t, e.get("/api/v2/account/projects/p2", goodToken), http.StatusNotFound)
}

// TestURLsUsePublicURL checks every URL the server writes in a body is
// built from the configured public URL, whatever Host or forwarding headers
// the request carried.
func TestURLsUsePublicURL(t *testing.T) {
	const pub = "https://gw.example.org/iri"
	e := newEnv(t, func(d *Deps) { allDeps(d); d.PublicURL = pub + "/" })
	proxy := []string{"X-Forwarded-Host", "inner.example.net", "X-Forwarded-Proto", "http", "X-Forwarded-Prefix", "/other"}
	var walk func(path string, v any)
	urls := 0
	walk = func(path string, v any) {
		switch v := v.(type) {
		case map[string]any:
			for k, c := range v {
				walk(path+"."+k, c)
			}
		case []any:
			for _, c := range v {
				walk(path, c)
			}
		case string:
			// Profiles and curies name specification documents, not this server.
			if !strings.Contains(v, "://") || strings.HasPrefix(v, "https://support.example.org") || strings.HasPrefix(v, "https://iri.science/") {
				return
			}
			urls++
			if !strings.HasPrefix(v, pub+"/") {
				t.Errorf("%s = %q, not under %s", path, v, pub)
			}
		}
	}
	for _, c := range []struct{ method, path, body string }{
		{"GET", "/api/v2/facility", ""},
		{"GET", "/api/v2/facility/sites/" + siteID, ""},
		{"GET", "/api/v2/status/resources", ""},
		{"POST", "/api/v2/compute/job/" + computeID, `{"executable":"/bin/true"}`},
		{"POST", "/api/v2/filesystem/ls/" + fsID, `{"path":"/home/alice"}`},
		{"GET", "/api/v2/task/task-ls", ""},
		{"GET", "/api/v2/nowhere", ""},
	} {
		var body io.Reader
		if c.body != "" {
			body = strings.NewReader(c.body)
		}
		r := e.do(c.method, c.path, goodToken, body, proxy...)
		var v any
		r.json(t, &v)
		walk(c.path, v)
	}
	if urls < 20 {
		t.Errorf("only %d URLs checked", urls)
	}
}

// A body the server cannot decode (here an integer beyond int64, which
// the schema allows) is 404 when the resource does not exist, as a
// decodable body would be, and 400 when it does.
func TestUndecodableBodyUnknownResource(t *testing.T) {
	e := newEnv(t, allDeps)
	huge := `{"executable": "/bin/true", "resources": {"memory": 9223372036854775808}}`
	hugeLines := `{"path": "/home/alice/f", "lines": 9223372036854775808}`
	cases := []struct {
		method, target, body string
		want                 int
	}{
		{http.MethodPost, "/api/v2/compute/job/0", huge, http.StatusNotFound},
		{http.MethodPut, "/api/v2/compute/job/0/1", huge, http.StatusNotFound},
		{http.MethodPost, "/api/v2/compute/job/" + fsID, huge, http.StatusNotFound},
		{http.MethodPost, "/api/v2/compute/job/" + computeID, huge, http.StatusBadRequest},
		{http.MethodPost, "/api/v2/filesystem/head/0", hugeLines, http.StatusNotFound},
		{http.MethodPost, "/api/v2/filesystem/tail/" + computeID, hugeLines, http.StatusNotFound},
		{http.MethodPost, "/api/v2/filesystem/head/" + fsID, hugeLines, http.StatusBadRequest},
		// No operation at this path and method.
		{http.MethodPost, "/api/v2/compute/job/" + computeID + "/x", huge, http.StatusMethodNotAllowed},
	}
	for _, c := range cases {
		r := e.do(c.method, c.target, goodToken, strings.NewReader(c.body))
		if r.code != c.want {
			t.Errorf("%s %s: %d, want %d; %s", c.method, c.target, r.code, c.want, r.body)
		}
	}

	// Upload: an unknown resource is 404 before the multipart body is read.
	body := "--b\r\nContent-Disposition: form-data; name=\"\x1f\"\r\n\r\nx\r\n--b--\r\n"
	for target, want := range map[string]int{
		"/api/v2/filesystem/upload/0?path=/home/alice/f":            http.StatusNotFound,
		"/api/v2/filesystem/upload/" + fsID + "?path=/home/alice/f": http.StatusBadRequest,
	} {
		r := e.do(http.MethodPost, target, goodToken, strings.NewReader(body), "Content-Type", "multipart/form-data; boundary=b")
		if r.code != want {
			t.Errorf("upload %s: %d, want %d; %s", target, r.code, want, r.body)
		}
	}
}
