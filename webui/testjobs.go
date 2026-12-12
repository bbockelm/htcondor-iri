package webui

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/bbockelm/htcondor-iri/api"
	"github.com/bbockelm/htcondor-iri/iri"
)

// Test jobs: a logged-in user submits a small preset job to check that
// the facility runs their work. Every call goes to the API handler
// in-process as the session's principal (iri.NewInProcessRequest), so it
// meets the checks a client's request meets, and the API's answer is
// passed back as it is. docs/design_notes/test-jobs.md has the design.

// testPreset is a job the test page offers.
type testPreset struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	// Param names the preset's integer parameter, "" for none; Min, Max
	// and Default bound it.
	Param   string `json:"param,omitempty"`
	Min     int    `json:"min"`
	Max     int    `json:"max"`
	Default int    `json:"default"`
	// MultiNode: offered only on resources that may run multi-node jobs.
	MultiNode bool `json:"multinode,omitempty"`
}

var testPresets = []testPreset{
	{ID: "hello", Title: "Hello world: print a greeting"},
	{ID: "sleep", Title: "Sleep for a number of seconds", Param: "seconds", Min: 1, Max: 600, Default: 30},
	{ID: "exit", Title: "Exit with a code", Param: "code", Min: 0, Max: 255, Default: 1},
	{ID: "multinode", Title: "Print each node's host name, on two nodes", MultiNode: true},
}

// Test job limits.
const (
	// testJobBurst test jobs an account may submit at once, and one more
	// each testJobEvery after that.
	testJobBurst = 5
	testJobEvery = time.Minute
	// testJobMemory is what each test job asks for, in bytes.
	testJobMemory = 128 << 20
	// maxTestRequest bounds the submit request's body.
	maxTestRequest = 4 << 10
)

// testJobRequest is the body of POST /web/api/test-jobs.
type testJobRequest struct {
	Resource string `json:"resource"`
	Preset   string `json:"preset"`
	Param    *int   `json:"param,omitempty"`
	Project  string `json:"project,omitempty"`
}

// spec builds the preset's JobSpec, or says what is wrong with the
// request.
func (q testJobRequest) spec(facility string) (api.JobSpec, string) {
	var preset *testPreset
	for i := range testPresets {
		if testPresets[i].ID == q.Preset {
			preset = &testPresets[i]
		}
	}
	if preset == nil {
		return api.JobSpec{}, "No such preset."
	}
	param := preset.Default
	if preset.Param != "" && q.Param != nil {
		param = *q.Param
	}
	if preset.Param != "" && (param < preset.Min || param > preset.Max) {
		return api.JobSpec{}, "The " + preset.Param + " must be from " + strconv.Itoa(preset.Min) + " to " + strconv.Itoa(preset.Max) + "."
	}
	var exe string
	args := []string{}
	nodes, runtime := 1, 0
	switch preset.ID {
	case "hello":
		exe, args = "/bin/echo", []string{"Hello from " + facility + "!"}
	case "sleep":
		exe, args, runtime = "/bin/sleep", []string{strconv.Itoa(param)}, param
	case "exit":
		exe, args = "/bin/sh", []string{"-c", "exit " + strconv.Itoa(param)}
	case "multinode":
		exe, nodes = "/bin/hostname", 2
	}
	name := "iri-test-" + preset.ID
	duration := runtime + 60
	cores, memory := 1, testJobMemory
	attrs := &api.JobAttributes{Duration: &duration}
	if q.Project != "" {
		attrs.Account = &q.Project
	}
	return api.JobSpec{
		Name:       &name,
		Executable: &exe,
		Arguments:  &args,
		Resources:  &api.ResourceSpec{NodeCount: &nodes, CpuCoresPerProcess: &cores, Memory: &memory},
		Attributes: attrs,
	}, ""
}

// testLimiter is a token bucket per account.
type testLimiter struct {
	mu sync.Mutex
	m  map[string]*testBucket
}

type testBucket struct {
	tokens float64
	last   time.Time
}

// take spends one of user's test jobs, or says how long until one is
// back.
func (l *testLimiter) take(user string, now time.Time) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.m == nil {
		l.m = map[string]*testBucket{}
	}
	rate := 1 / testJobEvery.Seconds()
	refill := func(b *testBucket) {
		b.tokens = math.Min(testJobBurst, b.tokens+now.Sub(b.last).Seconds()*rate)
		b.last = now
	}
	if len(l.m) > 10000 {
		for u, b := range l.m {
			if refill(b); b.tokens >= testJobBurst {
				delete(l.m, u)
			}
		}
	}
	b := l.m[user]
	if b == nil {
		b = &testBucket{tokens: testJobBurst, last: now}
		l.m[user] = b
	}
	refill(b)
	if b.tokens < 1 {
		return false, time.Duration((1 - b.tokens) / rate * float64(time.Second))
	}
	b.tokens--
	return true, 0
}

// csrfOK reports whether a state-changing request carries the session's
// CSRF token and comes from this site.
func (s *Server) csrfOK(r *http.Request, sess *session) bool {
	return s.sameOrigin(r) && subtle.ConstantTimeCompare([]byte(r.Header.Get(csrfHeader)), []byte(sess.csrf)) == 1
}

// apiAnswer is the API's answer to an in-process call.
type apiAnswer struct {
	status int
	header http.Header
	body   []byte
}

// recorder keeps an in-process call's answer.
type recorder struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (r *recorder) Header() http.Header { return r.header }
func (r *recorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return r.body.Write(b)
}
func (r *recorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
}

// callAPI runs one request through the API handler as the session's
// principal.
func (s *Server) callAPI(r *http.Request, sess *session, method, path string, body any) (apiAnswer, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return apiAnswer{}, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := iri.NewInProcessRequest(r.Context(), method, s.origin+path, rd, sess.p)
	if err != nil {
		return apiAnswer{}, err
	}
	req.RemoteAddr = r.RemoteAddr
	rec := &recorder{header: http.Header{}}
	s.api.ServeHTTP(rec, req)
	if rec.status == 0 {
		rec.status = http.StatusOK
	}
	return apiAnswer{status: rec.status, header: rec.header, body: rec.body.Bytes()}, nil
}

// relay writes the API's answer to the browser.
func relay(w http.ResponseWriter, a apiAnswer) {
	for _, k := range []string{"Content-Type", "Retry-After"} {
		if v := a.header.Get(k); v != "" {
			w.Header().Set(k, v)
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(a.status)
	_, _ = w.Write(a.body)
}

// testResources are the compute resources, with whether each may run
// multi-node jobs.
func (s *Server) testResources() []map[string]any {
	out := []map[string]any{}
	for _, r := range s.o.Resources {
		if r.Kind == "compute" {
			out = append(out, map[string]any{"id": r.ID, "name": r.Name, "multinode": r.MultiNode})
		}
	}
	return out
}

func (s *Server) apiUnavailable(w http.ResponseWriter) bool {
	if s.api == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "The API is not available to the web interface."})
		return true
	}
	return false
}

// handleTestOptions answers what the test page offers: the compute
// resources, the presets, and the user's projects (from the API, as the
// user).
func (s *Server) handleTestOptions(w http.ResponseWriter, r *http.Request, sess *session) {
	if s.apiUnavailable(w) {
		return
	}
	out := map[string]any{"resources": s.testResources(), "presets": testPresets, "projects": []string{}}
	a, err := s.callAPI(r, sess, http.MethodGet, iri.APIPrefix+"/account/projects", nil)
	switch {
	case err != nil:
		out["projects_error"] = err.Error()
	case a.status == http.StatusOK:
		var ps []api.Project
		if json.Unmarshal(a.body, &ps) == nil {
			ids := []string{}
			for _, p := range ps {
				ids = append(ids, p.Id)
			}
			out["projects"] = ids
		}
	case a.status != http.StatusNotImplemented:
		out["projects_error"] = problemDetail(a)
	}
	writeJSON(w, http.StatusOK, out)
}

// problemDetail is the detail of an API problem answer.
func problemDetail(a apiAnswer) string {
	var p struct {
		Detail string `json:"detail"`
		Title  string `json:"title"`
	}
	if json.Unmarshal(a.body, &p) == nil && (p.Detail != "" || p.Title != "") {
		if p.Detail != "" {
			return p.Detail
		}
		return p.Title
	}
	return http.StatusText(a.status)
}

// handleTestSubmit submits a preset test job as the session's user.
func (s *Server) handleTestSubmit(w http.ResponseWriter, r *http.Request, sess *session) {
	if !s.csrfOK(r, sess) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "csrf"})
		return
	}
	if s.apiUnavailable(w) {
		return
	}
	var q testJobRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxTestRequest))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&q); err != nil || q.Resource == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "The request must name a resource and a preset."})
		return
	}
	spec, bad := q.spec(s.o.Facility)
	if bad != "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": bad})
		return
	}
	if ok, wait := s.testLimit.take(sess.p.LocalUser, s.now()); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(max(1, int(math.Ceil(wait.Seconds())))))
		writeJSON(w, http.StatusTooManyRequests, map[string]string{
			"error": "You have submitted " + strconv.Itoa(testJobBurst) + " test jobs recently; you can submit another in a minute.",
		})
		return
	}
	// The job runs in the user's directory on the first filesystem, where
	// the deployment has one; else the backend's default.
	if dir := s.homeDir(r, sess); dir != "" {
		spec.Directory = &dir
	}
	r = r.WithContext(iri.WithTestJob(r.Context()))
	a, err := s.callAPI(r, sess, http.MethodPost, iri.APIPrefix+"/compute/job/"+url.PathEscape(q.Resource), spec)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.log.InfoContext(r.Context(), "web test job", "user", sess.p.LocalUser, "resource", q.Resource, "preset", q.Preset, "status", a.status)
	relay(w, a)
}

// handleTestStatus answers one of the user's jobs, from the API.
func (s *Server) handleTestStatus(w http.ResponseWriter, r *http.Request, sess *session) {
	if s.apiUnavailable(w) {
		return
	}
	a, err := s.callAPI(r, sess, http.MethodGet,
		iri.APIPrefix+"/compute/status/"+url.PathEscape(r.PathValue("resource"))+"/"+url.PathEscape(r.PathValue("job")), nil)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	relay(w, a)
}

// handleTestCancel cancels one of the user's jobs, through the API.
func (s *Server) handleTestCancel(w http.ResponseWriter, r *http.Request, sess *session) {
	if !s.csrfOK(r, sess) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "csrf"})
		return
	}
	if s.apiUnavailable(w) {
		return
	}
	a, err := s.callAPI(r, sess, http.MethodDelete,
		iri.APIPrefix+"/compute/cancel/"+url.PathEscape(r.PathValue("resource"))+"/"+url.PathEscape(r.PathValue("job")), nil)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	relay(w, a)
}

// homeDir is the user's location on the first filesystem resource, from
// the API as the user; "" when there is none.
func (s *Server) homeDir(r *http.Request, sess *session) string {
	for _, res := range s.o.Resources {
		if res.Kind != "filesystem" {
			continue
		}
		a, err := s.callAPI(r, sess, http.MethodGet, iri.APIPrefix+"/storage/locations/"+url.PathEscape(res.ID), nil)
		if err != nil || a.status != http.StatusOK {
			return ""
		}
		var locs []struct {
			Path string `json:"path"`
		}
		if json.Unmarshal(a.body, &locs) == nil && len(locs) > 0 {
			return locs[0].Path
		}
		return ""
	}
	return ""
}
