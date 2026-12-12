package tasks

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers"
	"github.com/getkin/kin-openapi/routers/gorillamux"

	"github.com/bbockelm/htcondor-iri/api"
	"github.com/bbockelm/htcondor-iri/iri"
	"github.com/bbockelm/htcondor-iri/principal"
	"github.com/bbockelm/htcondor-iri/spec"
)

type tokenAuth map[string]string

func (a tokenAuth) Authenticate(_ context.Context, bearer string) (principal.Principal, error) {
	if u, ok := a[bearer]; ok {
		return principal.Principal{LocalUser: u, Provider: "test"}, nil
	}
	return principal.Principal{}, errors.New("bad token")
}

// httpEnv serves the IRI handler with Tasks on the fake queue, and checks
// every response against the pinned specification.
type httpEnv struct {
	*env
	srv    *httptest.Server
	router routers.Router
}

func newHTTPEnv(t *testing.T) *httpEnv {
	t.Helper()
	e := newEnv(t)
	lm := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	h := iri.New(iri.Deps{
		Catalog: iri.Catalog{
			Facility: iri.FacilityInfo{ID: "fac", Name: "Test", ShortName: "test", LastModified: lm},
			Sites:    []iri.SiteInfo{{ID: "site", Name: "Site", LastModified: lm}},
			Resources: []iri.ResourceInfo{{ID: fsID, Name: "home", Group: "storage", Type: iri.TypeStorageFilesystem,
				Kind: iri.KindFilesystem, SiteID: "site", LastModified: lm}},
		},
		Authenticators: []principal.Authenticator{tokenAuth{"alice-token": "alice", "bob-token": "bob"}},
		Tasks:          e.ts,
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	doc, err := openapi3.NewLoader().LoadFromData(spec.YAML())
	if err != nil {
		t.Fatal(err)
	}
	doc.Servers = nil
	router, err := gorillamux.NewRouter(doc)
	if err != nil {
		t.Fatal(err)
	}
	return &httpEnv{env: e, srv: srv, router: router}
}

// call sends one request as token and validates the response against the
// specification; it returns the status and body.
func (h *httpEnv) call(method, path, token, contentType string, body []byte) (int, []byte) {
	h.t.Helper()
	req, err := http.NewRequest(method, h.srv.URL+"/api/v2"+path, bytes.NewReader(body))
	if err != nil {
		h.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		h.t.Fatal(err)
	}
	if resp.StatusCode/100 != 2 {
		// Problems are application/problem+json, which the specification
		// does not list; their shape is the handler's concern.
		return resp.StatusCode, data
	}
	route, params, err := h.router.FindRoute(req)
	if err != nil {
		h.t.Fatalf("%s %s: no route in the spec: %v", method, path, err)
	}
	err = openapi3filter.ValidateResponse(context.Background(), &openapi3filter.ResponseValidationInput{
		RequestValidationInput: &openapi3filter.RequestValidationInput{Request: req, PathParams: params, Route: route,
			Options: &openapi3filter.Options{AuthenticationFunc: openapi3filter.NoopAuthenticationFunc, ExcludeRequestBody: true}},
		Status: resp.StatusCode,
		Header: resp.Header,
		Body:   io.NopCloser(bytes.NewReader(data)),
		Options: &openapi3filter.Options{
			IncludeResponseStatus: true,
			MultiError:            true,
		},
	})
	if err != nil {
		h.t.Errorf("%s %s: response %d does not match the specification: %v\n%s", method, path, resp.StatusCode, err, data)
	}
	return resp.StatusCode, data
}

func (h *httpEnv) postJSON(path string, body any) (int, []byte) {
	h.t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		h.t.Fatal(err)
	}
	return h.call(http.MethodPost, path, "alice-token", "application/json", b)
}

// runLatest runs the newest job, as the schedd would.
func (h *httpEnv) runLatest() {
	h.q.mu.Lock()
	c := h.q.next
	h.q.mu.Unlock()
	h.q.run(c)
}

func (h *httpEnv) task(id, token string) (int, api.Task) {
	h.t.Helper()
	code, data := h.call(http.MethodGet, "/task/"+url.PathEscape(id), token, "", nil)
	var task api.Task
	if code == http.StatusOK {
		if err := json.Unmarshal(data, &task); err != nil {
			h.t.Fatalf("task body: %v: %s", err, data)
		}
	}
	return code, task
}

// TestHTTPEveryOperation drives every filesystem operation through the IRI
// handler, the way a client does: submit, follow task_uri, read the result.
func TestHTTPEveryOperation(t *testing.T) {
	h := newHTTPEnv(t)
	h.write("f.txt", "alpha\nbeta\n")
	r := h.root
	ops := []struct {
		method, op string
		body       any
	}{
		{http.MethodPost, "mkdir", map[string]any{"path": r + "/d", "parent": true}},
		{http.MethodPost, "ls", map[string]any{"path": r}},
		{http.MethodPost, "stat", map[string]any{"path": r + "/f.txt"}},
		{http.MethodPost, "file", map[string]any{"path": r + "/f.txt"}},
		{http.MethodPost, "head", map[string]any{"path": r + "/f.txt", "lines": 1}},
		{http.MethodPost, "tail", map[string]any{"path": r + "/f.txt", "bytes": 3}},
		{http.MethodPost, "view", map[string]any{"path": r + "/f.txt", "size": 5, "offset": 0}},
		{http.MethodPost, "checksum", map[string]any{"path": r + "/f.txt"}},
		{http.MethodPost, "chmod", map[string]any{"path": r + "/f.txt", "mode": "640"}},
		{http.MethodPost, "cp", map[string]any{"path": r + "/f.txt", "target_path": r + "/c.txt"}},
		{http.MethodPost, "mv", map[string]any{"path": r + "/c.txt", "target_path": r + "/m.txt"}},
		{http.MethodPost, "symlink", map[string]any{"path": r + "/f.txt", "link_path": r + "/l"}},
		{http.MethodPost, "compress", map[string]any{"path": r + "/d", "target_path": r + "/d.tgz"}},
		{http.MethodPost, "extract", map[string]any{"path": r + "/d.tgz", "target_path": r + "/x"}},
		{http.MethodPost, "download", map[string]any{"path": r + "/f.txt"}},
		{http.MethodPost, "rm", map[string]any{"path": r + "/m.txt"}},
	}
	ids := map[string]bool{}
	for _, o := range ops {
		b, _ := json.Marshal(o.body)
		code, data := h.call(o.method, "/filesystem/"+o.op+"/"+fsID, "alice-token", "application/json", b)
		if code/100 != 2 {
			t.Fatalf("%s: %d %s", o.op, code, data)
		}
		var sub api.TaskSubmitResponse
		if err := json.Unmarshal(data, &sub); err != nil || sub.TaskUri == nil || !strings.HasSuffix(*sub.TaskUri, "/api/v2/task/"+sub.TaskId) {
			t.Fatalf("%s: submit response %s (%v)", o.op, data, err)
		}
		if ids[sub.TaskId] {
			t.Fatalf("%s: task id %s reused", o.op, sub.TaskId)
		}
		ids[sub.TaskId] = true
		h.runLatest()
		code, task := h.task(sub.TaskId, "alice-token")
		if code != http.StatusOK || statusOf(task) != api.TaskStatusCompleted {
			t.Errorf("%s: %d %s %s", o.op, code, statusOf(task), mustJSON(t, task.Result))
			continue
		}
		if o.op == "download" {
			s, _ := outputOf(t, task).(string)
			if b, err := base64.StdEncoding.DecodeString(s); err != nil || string(b) != "alpha\nbeta\n" {
				t.Errorf("download output %q", s)
			}
		}
		if c, _ := h.task(sub.TaskId, "bob-token"); c != http.StatusNotFound {
			t.Errorf("%s: bob reads alice's task: %d", o.op, c)
		}
	}

	// upload, multipart.
	var mp bytes.Buffer
	w := multipart.NewWriter(&mp)
	fw, _ := w.CreateFormFile("file", "u.txt")
	_, _ = fw.Write([]byte("uploaded\n"))
	_ = w.Close()
	code, data := h.call(http.MethodPost, "/filesystem/upload/"+fsID+"?path="+url.QueryEscape(r+"/u.txt"), "alice-token", w.FormDataContentType(), mp.Bytes())
	if code != http.StatusOK {
		t.Fatalf("upload: %d %s", code, data)
	}
	var sub api.TaskSubmitResponse
	_ = json.Unmarshal(data, &sub)
	ids[sub.TaskId] = true
	h.runLatest()
	if _, task := h.task(sub.TaskId, "alice-token"); statusOf(task) != api.TaskStatusCompleted {
		t.Errorf("upload: %s %v", statusOf(task), task.Result)
	}
	if b, err := os.ReadFile(r + "/u.txt"); err != nil || string(b) != "uploaded\n" {
		t.Errorf("uploaded file %q %v", b, err)
	}

	// chown is not offered.
	if code, _ := h.postJSON("/filesystem/chown/"+fsID, map[string]any{"path": r + "/f.txt", "owner": "bob"}); code != http.StatusNotImplemented {
		t.Errorf("chown: %d", code)
	}
	// An escape fails as a task, not as a request.
	code, data = h.postJSON("/filesystem/view/"+fsID, map[string]any{"path": "/etc/passwd"})
	_ = json.Unmarshal(data, &sub)
	h.runLatest()
	if _, task := h.task(sub.TaskId, "alice-token"); code != http.StatusOK || statusOf(task) != api.TaskStatusFailed {
		t.Errorf("escape: %d %s", code, statusOf(task))
	}
	ids[sub.TaskId] = true

	// The listing holds every task once, and only alice's.
	code, data = h.call(http.MethodGet, "/task", "alice-token", "", nil)
	var list []api.Task
	if err := json.Unmarshal(data, &list); err != nil || code != http.StatusOK || len(list) != len(ids) {
		t.Fatalf("list: %d %d tasks (want %d) %v", code, len(list), len(ids), err)
	}
	if code, data := h.call(http.MethodGet, "/task", "bob-token", "", nil); code != http.StatusOK || string(bytes.TrimSpace(data)) != "[]" {
		t.Errorf("bob's list: %d %s", code, data)
	}

	// Delete: the spec's message, then the task is gone.
	id := list[0].Id
	if code, data := h.call(http.MethodDelete, "/task/"+id, "bob-token", "", nil); code != http.StatusNotFound {
		t.Errorf("bob deletes alice's task: %d %s", code, data)
	}
	code, data = h.call(http.MethodDelete, "/task/"+id, "alice-token", "", nil)
	var msg string
	if err := json.Unmarshal(data, &msg); err != nil || code != http.StatusOK || msg != "Task "+id+" deleted successfully" {
		t.Errorf("delete: %d %s", code, data)
	}
	if c, _ := h.task(id, "alice-token"); c != http.StatusNotFound {
		t.Errorf("deleted task: %d", c)
	}
	if len(ids) != len(ops)+2 {
		t.Errorf("ran %d tasks, want %d", len(ids), len(ops)+2)
	}
}
