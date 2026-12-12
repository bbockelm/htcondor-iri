package webui

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/iri"
	"github.com/bbockelm/htcondor-iri/principal"
	"github.com/bbockelm/htcondor-iri/test/tokenissuer"
	"github.com/bbockelm/htcondor-iri/test/webui/fakecompute"
)

// apiEnv is an env whose web interface is mounted on the real API handler
// (iri.New) over a fake compute backend.
type apiEnv struct {
	*env
	compute *fakecompute.Compute
	res     string // the compute resource's id
}

func newAPIEnv(t *testing.T, mod ...func(*Options)) *apiEnv {
	t.Helper()
	cfg, err := config.FromParams(mapParams{
		"IRI_FACILITY_NAME": "Test Facility", "IRI_FACILITY_SHORT_NAME": "test",
		"IRI_COMPUTE_RESOURCES": "pool",
	})
	if err != nil {
		t.Fatal(err)
	}
	var res string
	for _, r := range cfg.Resources() {
		if r.Kind == config.KindCompute {
			res = r.ID
		}
	}
	mods := append([]func(*Options){func(o *Options) {
		o.Resources = []Resource{{ID: res, Name: "pool", Kind: "compute"}, {ID: "res-home", Name: "home", Kind: "filesystem"}}
	}}, mod...)
	e := newEnv(t, mods...)
	fc := fakecompute.New(500)
	api := iri.New(iri.Deps{
		Catalog:        cfg.Catalog(time.Now()),
		Authenticators: []principal.Authenticator{e.srv.o.Login.Provider},
		Compute:        fc,
		Account:        fakecompute.Account{},
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	e.http.Config.Handler = e.srv.Mount(api)
	return &apiEnv{env: e, compute: fc, res: res}
}

// csrf returns the headers a page sends on a state-changing request.
func (b *browser) csrf() http.Header {
	return http.Header{"X-Csrf-Token": {b.session().CSRFToken}, "Origin": {b.e.http.URL}, "Sec-Fetch-Site": {"same-origin"}}
}

// post sends a JSON body with headers h.
func (b *browser) post(path string, body any, h http.Header) (int, map[string]any) {
	b.t.Helper()
	raw, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", b.e.http.URL+path, strings.NewReader(string(raw)))
	for k, v := range h {
		req.Header[k] = v
	}
	req.Header.Set("Content-Type", "application/json")
	for _, c := range b.cookies {
		req.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
	}
	resp, err := noRedirect.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func TestTestJobSubmit(t *testing.T) {
	e := newAPIEnv(t)
	alice := e.browser()
	alice.login("alice-sub", "")

	var opts map[string]any
	if code := alice.getJSON("/web/api/test-jobs/options", &opts); code != http.StatusOK {
		t.Fatalf("options: %d", code)
	}
	if rs := opts["resources"].([]any); len(rs) != 1 || rs[0].(map[string]any)["id"] != e.res {
		t.Errorf("resources %v", rs)
	}
	if ps := opts["presets"].([]any); len(ps) != len(testPresets) {
		t.Errorf("presets %v", ps)
	}
	if ps := opts["projects"].([]any); len(ps) != 2 || ps[0] != "alice-project" {
		t.Errorf("projects %v (from the API, as alice)", ps)
	}

	code, job := alice.post("/web/api/test-jobs", map[string]any{"resource": e.res, "preset": "hello"}, alice.csrf())
	if code != http.StatusOK || job["id"] != "500.0" {
		t.Fatalf("submit: %d %v", code, job)
	}
	jobs := e.compute.Jobs()
	if len(jobs) != 1 {
		t.Fatalf("%d jobs", len(jobs))
	}
	j := jobs[0]
	if j.Owner != "alice" || !j.Test || *j.Spec.Name != "iri-test-hello" || *j.Spec.Executable != "/bin/echo" ||
		(*j.Spec.Arguments)[0] != "Hello from Test Facility!" || *j.Spec.Resources.NodeCount != 1 || *j.Spec.Attributes.Duration != 60 {
		t.Errorf("job %+v", j)
	}
	var st map[string]any
	if code := alice.getJSON("/web/api/test-jobs/"+e.res+"/500.0", &st); code != http.StatusOK || st["id"] != "500.0" {
		t.Errorf("status: %d %v", code, st)
	}

	// Presets and their parameters.
	for _, c := range []struct {
		body map[string]any
		exe  string
		args []string
	}{
		{map[string]any{"resource": e.res, "preset": "sleep", "param": 5}, "/bin/sleep", []string{"5"}},
		{map[string]any{"resource": e.res, "preset": "exit", "param": 7}, "/bin/sh", []string{"-c", "exit 7"}},
	} {
		if code, out := alice.post("/web/api/test-jobs", c.body, alice.csrf()); code != http.StatusOK {
			t.Fatalf("%v: %d %v", c.body, code, out)
		}
		jobs := e.compute.Jobs()
		j := jobs[len(jobs)-1]
		if *j.Spec.Executable != c.exe || strings.Join(*j.Spec.Arguments, " ") != strings.Join(c.args, " ") {
			t.Errorf("%v: ran %s %v", c.body, *j.Spec.Executable, *j.Spec.Arguments)
		}
	}
	if d := *e.compute.Jobs()[1].Spec.Attributes.Duration; d != 65 {
		t.Errorf("sleep 5 asks for %d seconds", d)
	}
}

func TestTestJobRefusals(t *testing.T) {
	e := newAPIEnv(t)
	anon := e.browser()
	if code, _ := anon.post("/web/api/test-jobs", map[string]any{"resource": e.res, "preset": "hello"}, nil); code != http.StatusUnauthorized {
		t.Errorf("logged out: %d", code)
	}
	alice := e.browser()
	alice.login("alice-sub", "")
	good := map[string]any{"resource": e.res, "preset": "hello"}
	csrf := alice.csrf()
	for name, h := range map[string]http.Header{
		"no token":      {},
		"wrong token":   {"X-Csrf-Token": {"nope"}},
		"other origin":  {"X-Csrf-Token": csrf["X-Csrf-Token"], "Origin": {"https://evil.example.com"}},
		"cross-site":    {"X-Csrf-Token": csrf["X-Csrf-Token"], "Sec-Fetch-Site": {"cross-site"}},
		"origin + site": {"X-Csrf-Token": csrf["X-Csrf-Token"], "Origin": {e.http.URL}, "Sec-Fetch-Site": {"same-site"}},
	} {
		if code, _ := alice.post("/web/api/test-jobs", good, h); code != http.StatusForbidden {
			t.Errorf("%s: %d", name, code)
		}
	}
	for name, body := range map[string]any{
		"unknown preset":      map[string]any{"resource": e.res, "preset": "rm-rf"},
		"sleep too long":      map[string]any{"resource": e.res, "preset": "sleep", "param": 601},
		"negative exit":       map[string]any{"resource": e.res, "preset": "exit", "param": -1},
		"no resource":         map[string]any{"preset": "hello"},
		"another user":        map[string]any{"resource": e.res, "preset": "hello", "user": "bob"},
		"a JobSpec":           map[string]any{"resource": e.res, "preset": "hello", "executable": "/bin/rm"},
		"not an object":       []string{"hello"},
		"string param":        map[string]any{"resource": e.res, "preset": "sleep", "param": "5"},
		"param on hello only": map[string]any{"resource": e.res, "preset": "hello", "param": 3, "extra": true},
	} {
		if code, _ := alice.post("/web/api/test-jobs", body, alice.csrf()); code != http.StatusBadRequest {
			t.Errorf("%s: %d", name, code)
		}
	}
	if n := len(e.compute.Jobs()); n != 0 {
		t.Fatalf("%d jobs submitted by refused requests", n)
	}

	// The API's refusals come back as its problem details.
	code, out := alice.post("/web/api/test-jobs", map[string]any{"resource": e.res, "preset": "hello", "project": fakecompute.NoAllocation}, alice.csrf())
	if code != http.StatusForbidden || out["title"] != "No allocation" || !strings.Contains(out["detail"].(string), "no allocation") {
		t.Errorf("no allocation: %d %v", code, out)
	}
	code, out = alice.post("/web/api/test-jobs", map[string]any{"resource": e.res, "preset": "multinode"}, alice.csrf())
	if code != http.StatusNotImplemented || out["detail"] == nil {
		t.Errorf("multinode here: %d %v", code, out)
	}
	code, out = alice.post("/web/api/test-jobs", map[string]any{"resource": "no-such-resource", "preset": "hello"}, alice.csrf())
	if code != http.StatusNotFound || out["status"] == nil {
		t.Errorf("unknown resource: %d %v", code, out)
	}
}

// TestTestJobsAreTheUsersOwn: status and cancel go through the API as the
// session's user, so bob neither sees nor cancels alice's test job.
func TestTestJobsAreTheUsersOwn(t *testing.T) {
	e := newAPIEnv(t)
	alice, bob := e.browser(), e.browser()
	alice.login("alice-sub", "")
	bob.login("bob-sub", "")
	code, job := alice.post("/web/api/test-jobs", map[string]any{"resource": e.res, "preset": "sleep", "param": 300}, alice.csrf())
	if code != http.StatusOK {
		t.Fatalf("submit: %d %v", code, job)
	}
	id := job["id"].(string)
	path := "/web/api/test-jobs/" + e.res + "/" + id
	if code := bob.getJSON(path, nil); code != http.StatusNotFound {
		t.Errorf("bob reads alice's job: %d", code)
	}
	if code, _ := bob.post(path+"/cancel", nil, bob.csrf()); code != http.StatusNotFound {
		t.Errorf("bob cancels alice's job: %d", code)
	}
	if e.compute.Jobs()[0].Canceled {
		t.Fatal("alice's job was canceled by bob")
	}
	if code, _ := alice.post(path+"/cancel", nil, nil); code != http.StatusForbidden {
		t.Errorf("cancel without the CSRF token: %d", code)
	}
	if code, out := alice.post(path+"/cancel", nil, alice.csrf()); code/100 != 2 {
		t.Errorf("alice cancels her job: %d %v", code, out)
	}
	if !e.compute.Jobs()[0].Canceled {
		t.Error("alice's cancel did nothing")
	}
	// An administrator submits as themself only.
	ops := e.browser()
	ops.login("ops-sub", "")
	if code, _ := ops.post("/web/api/test-jobs", map[string]any{"resource": e.res, "preset": "hello"}, ops.csrf()); code != http.StatusOK {
		t.Fatalf("ops submit: %d", code)
	}
	if j := e.compute.Jobs()[1]; j.Owner != "ops" {
		t.Errorf("ops's test job is owned by %s", j.Owner)
	}
}

// TestTestJobMarkOnlyFromTheWebInterface: a client's job through the API
// with a bearer token is not a test job.
func TestTestJobMarkOnlyFromTheWebInterface(t *testing.T) {
	e := newAPIEnv(t)
	tok, err := e.iss.Mint(tokenissuer.Token{Subject: "alice-sub", Audience: []string{"https://iri.test"}})
	if err != nil {
		t.Fatal(err)
	}
	body := `{"name":"client","executable":"/bin/true","resources":{"node_count":1}}`
	req, _ := http.NewRequest("POST", e.http.URL+"/api/v2/compute/job/"+e.res, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("client submit: %s", resp.Status)
	}
	if j := e.compute.Jobs()[0]; j.Test || j.Owner != "alice" {
		t.Errorf("client job %+v", j)
	}
}

// TestInProcessTokenOnlyInProcess: the bearer token of an in-process call
// authenticates nothing when it arrives without its context.
func TestInProcessTokenOnlyInProcess(t *testing.T) {
	e := newAPIEnv(t)
	p := principal.Principal{LocalUser: "alice", Provider: "stub"}
	path := e.http.URL + "/api/v2/compute/status/" + e.res + "/1.0"
	in, err := iri.NewInProcessRequest(t.Context(), "GET", path, nil, p)
	if err != nil {
		t.Fatal(err)
	}
	// In process: authenticated (alice has no such job: 404, not 401).
	rec := &recorder{header: http.Header{}}
	e.srv.api.ServeHTTP(rec, in)
	if rec.status != http.StatusNotFound {
		t.Errorf("in-process call: %d %s", rec.status, rec.body.String())
	}
	// The same token over the network: 401.
	req, _ := http.NewRequest("GET", path, nil)
	req.Header.Set("Authorization", in.Header.Get("Authorization"))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("the in-process token over the network: %s", resp.Status)
	}
	// Another token with the context: 401.
	in2, _ := iri.NewInProcessRequest(t.Context(), "GET", path, nil, p)
	in2.Header.Set("Authorization", "Bearer guess")
	rec = &recorder{header: http.Header{}}
	e.srv.api.ServeHTTP(rec, in2)
	if rec.status != http.StatusUnauthorized {
		t.Errorf("a wrong token with the context: %d", rec.status)
	}
}

func TestTestJobLimit(t *testing.T) {
	now := time.Unix(1700001000, 0)
	e := newAPIEnv(t, func(o *Options) { o.Now = func() time.Time { return now } })
	alice, bob := e.browser(), e.browser()
	alice.login("alice-sub", "")
	bob.login("bob-sub", "")
	body := map[string]any{"resource": e.res, "preset": "hello"}
	for i := range testJobBurst {
		if code, out := alice.post("/web/api/test-jobs", body, alice.csrf()); code != http.StatusOK {
			t.Fatalf("submit %d: %d %v", i, code, out)
		}
	}
	code, _ := alice.post("/web/api/test-jobs", body, alice.csrf())
	if code != http.StatusTooManyRequests {
		t.Errorf("over the limit: %d", code)
	}
	if code, _ := bob.post("/web/api/test-jobs", body, bob.csrf()); code != http.StatusOK {
		t.Errorf("bob, under his own limit: %d", code)
	}
	now = now.Add(testJobEvery)
	if code, _ := alice.post("/web/api/test-jobs", body, alice.csrf()); code != http.StatusOK {
		t.Errorf("a minute later: %d", code)
	}
	if n := len(e.compute.Jobs()); n != testJobBurst+2 {
		t.Errorf("%d jobs", n)
	}
}

func TestTestJobMarkInActivity(t *testing.T) {
	e := newEnv(t)
	e.mirror.ads[tableJobs] = append(e.mirror.ads[tableJobs], jobAd("alice", 110, 1, 0, "iri-test-hello")+"\nIriTestJob = true")
	b := e.browser()
	b.login("alice-sub", "")
	var got activityResponse
	b.getJSON("/web/api/activity", &got)
	marked := map[string]bool{}
	for _, r := range got.Rows {
		marked[r.ID] = r.Test
	}
	if !marked["110.0"] || marked["101.0"] {
		t.Errorf("test marks %v", marked)
	}
}
