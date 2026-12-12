package selftest

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bbockelm/htcondor-iri/internal/config"
)

// fakeAPI is the slice of the IRI API the end-to-end check uses.
type fakeAPI struct {
	mu        sync.Mutex
	token     string
	jobEnd    string // the job's final state; "" never ends
	stdout    func(marker string) string
	marker    string
	ops       []string // filesystem operations, with their path
	taskReads map[string]int
	taskOut   map[string]any
	deleted   int
	canceled  int
	statuses  int
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer "+f.token {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"title":"Unauthorized","detail":"token refused"}`))
		return
	}
	p := strings.TrimPrefix(r.URL.Path, "/api/v2")
	seg := strings.Split(strings.Trim(p, "/"), "/")
	reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	switch {
	case p == "/account/whoami":
		reply(map[string]string{"username": "alice"})
	case r.Method == http.MethodPost && seg[0] == "filesystem":
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		id := fmt.Sprintf("task-%d", len(f.ops))
		f.ops = append(f.ops, seg[1]+" "+fmt.Sprint(body["path"]))
		var out any = "ok"
		if seg[1] == "download" {
			out = base64.StdEncoding.EncodeToString([]byte(f.stdout(f.marker)))
		}
		f.taskOut[id] = out
		w.WriteHeader(http.StatusCreated)
		reply(map[string]string{"task_id": id})
	case seg[0] == "task" && r.Method == http.MethodGet:
		f.taskReads[seg[1]]++
		st := "pending"
		if f.taskReads[seg[1]] > 1 {
			st = "completed"
		}
		reply(map[string]any{"status": st, "result": map[string]any{"output": f.taskOut[seg[1]]}})
	case seg[0] == "task" && r.Method == http.MethodDelete:
		f.deleted++
	case p == "/compute/job/cid" && r.Method == http.MethodPost:
		var spec struct {
			Arguments []string `json:"arguments"`
		}
		_ = json.NewDecoder(r.Body).Decode(&spec)
		f.marker = strings.Trim(strings.TrimPrefix(spec.Arguments[1], "echo "), "'")
		w.WriteHeader(http.StatusCreated)
		reply(map[string]string{"id": "42"})
	case p == "/compute/status/cid/42":
		f.statuses++
		st := map[string]any{"state": "queued"}
		switch {
		case f.statuses == 2 && f.jobEnd != "":
			st["state"] = "active"
		case f.statuses > 2 && f.jobEnd != "":
			st["state"] = f.jobEnd
			if f.jobEnd == "failed" {
				st["message"] = "exit code 1"
			}
		}
		reply(map[string]any{"status": st})
	case p == "/compute/cancel/cid/42":
		f.canceled++
	default:
		http.NotFound(w, r)
	}
}

func runFake(t *testing.T, f *fakeAPI, token string, deadline time.Duration) *Report {
	t.Helper()
	if f.token == "" {
		f.token = "good"
	}
	if f.stdout == nil {
		f.stdout = func(m string) string { return m + "\n" }
	}
	f.taskReads, f.taskOut = map[string]int{}, map[string]any{}
	srv := httptest.NewServer(f)
	defer srv.Close()
	r := &Report{}
	RunE2E(context.Background(), r, E2E{
		BaseURL: srv.URL, Token: token, Client: srv.Client(),
		Compute:    config.ComputeResource{Name: "pool", ID: "cid"},
		Filesystem: config.Filesystem{Name: "home", ID: "fid", UserPath: "/home/%u"},
		Deadline:   deadline, Poll: time.Millisecond,
	})
	return r
}

func TestE2E(t *testing.T) {
	t.Run("completes", func(t *testing.T) {
		f := &fakeAPI{jobEnd: "completed"}
		r := runFake(t, f, "good", time.Minute)
		for _, c := range []string{"token", "mkdir", "submit", "job", "output", "cleanup"} {
			want(t, r, "e2e", c, Pass, "")
		}
		if r.Failed() || r.Count(Pass) != 6 {
			t.Errorf("want 6 passes:\n%s", text(r))
		}
		if len(f.ops) != 3 || !strings.HasPrefix(f.ops[0], "mkdir /home/alice/iri-self-test-") {
			t.Fatalf("filesystem operations: %q", f.ops)
		}
		dir := strings.TrimPrefix(f.ops[0], "mkdir ")
		if f.ops[1] != "download "+dir+"/out.txt" || f.ops[2] != "rm "+dir {
			t.Errorf("filesystem operations: %q", f.ops)
		}
		if f.deleted != 3 {
			t.Errorf("deleted %d tasks, want 3", f.deleted)
		}
		tl := text(r)
		for _, s := range []string{"token accepted for local user alice", "job 42 queued", "job 42 active", "job 42 completed", "stdout downloaded and matches", "deleted 3 task(s)"} {
			if !strings.Contains(tl, s) {
				t.Errorf("timeline lacks %q:\n%s", s, tl)
			}
		}
	})

	t.Run("token refused", func(t *testing.T) {
		f := &fakeAPI{jobEnd: "completed"}
		r := runFake(t, f, "bad", time.Minute)
		want(t, r, "e2e", "token", Fail, "HTTP 401: Unauthorized token refused")
		if len(f.ops) != 0 {
			t.Errorf("ran operations without a token: %q", f.ops)
		}
	})

	t.Run("job fails", func(t *testing.T) {
		f := &fakeAPI{jobEnd: "failed"}
		r := runFake(t, f, "good", time.Minute)
		want(t, r, "e2e", "job", Fail, "ended failed: exit code 1")
		want(t, r, "e2e", "cleanup", Pass, "removed /home/alice/")
	})

	t.Run("wrong output", func(t *testing.T) {
		f := &fakeAPI{jobEnd: "completed", stdout: func(string) string { return "something else\n" }}
		r := runFake(t, f, "good", time.Minute)
		want(t, r, "e2e", "output", Fail, `stdout is "something else"`)
	})

	t.Run("never runs", func(t *testing.T) {
		f := &fakeAPI{}
		r := runFake(t, f, "good", 200*time.Millisecond)
		want(t, r, "e2e", "job", Fail, `did not finish within 200ms (last state "queued")`)
		if f.canceled != 1 {
			t.Errorf("the job was canceled %d times, want 1", f.canceled)
		}
		want(t, r, "e2e", "cleanup", Pass, "removed")
	})
}

func TestPickResources(t *testing.T) {
	cfg := load(t, knobs("IRI_COMPUTE_RESOURCES", "pool", "IRI_FILESYSTEMS", "scratch home",
		"IRI_FILESYSTEM_scratch_ROOT", "/scratch", "IRI_FILESYSTEM_home_ROOT", "/home", "IRI_FILESYSTEM_home_USER_PATH", "/home/%u"))
	c, fs, err := PickResources(cfg)
	if err != nil || c.Name != "pool" || fs.Name != "home" {
		t.Errorf("PickResources = %s, %s, %v", c.Name, fs.Name, err)
	}
	if _, _, err := PickResources(load(t, knobs())); err != ErrNoResource {
		t.Errorf("no resources: %v", err)
	}
}

func TestCheckBaseURL(t *testing.T) {
	for u, ok := range map[string]bool{
		"https://iri.example.org": true,
		"http://127.0.0.1:8443":   true,
		"http://localhost:8443":   true,
		"http://[::1]:8443":       true,
		"http://iri.example.org":  false,
		"http://10.0.0.1:8443":    false,
		"ftp://iri.example.org":   false,
		"/api/v2":                 false,
	} {
		if err := CheckBaseURL(u); (err == nil) != ok {
			t.Errorf("%s: %v", u, err)
		}
	}
	// RunE2E refuses before sending anything.
	f := &fakeAPI{jobEnd: "completed"}
	f.token = "good"
	srv := httptest.NewServer(f)
	defer srv.Close()
	r := &Report{}
	RunE2E(context.Background(), r, E2E{BaseURL: "http://iri.example.org", Token: "good", Client: srv.Client()})
	want(t, r, "e2e", "url", Fail, "in the clear")
	if len(r.Results) != 1 || len(f.ops) != 0 {
		t.Errorf("ran past the URL check:\n%s", text(r))
	}
}
