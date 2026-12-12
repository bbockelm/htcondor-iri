package selftest

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/bbockelm/htcondor-iri/internal/config"
)

// E2E configures the end-to-end check: through the server's public API,
// make a directory with a filesystem task, submit a small job writing its
// stdout there, follow it to completion, download the stdout with a
// filesystem task, compare, and remove the directory.
type E2E struct {
	// BaseURL is the server's root URL, without /api/v2.
	BaseURL string
	// Token is the bearer token.
	Token  string
	Client *http.Client
	// Compute is the resource the job goes to; Filesystem holds its
	// working directory.
	Compute    config.ComputeResource
	Filesystem config.Filesystem
	// Dir, when set, is the directory to work in; otherwise a new
	// directory in the caller's storage location on Filesystem.
	Dir string
	// Deadline bounds the whole check (default 10 minutes); Poll is the
	// interval between status reads (default 1 s).
	Deadline time.Duration
	Poll     time.Duration
	Now      func() time.Time
}

type e2eRun struct {
	o     E2E
	r     *Report
	start time.Time
	tasks []string
}

const e2eGroup = "e2e"

// ErrCleartextURL: the base URL is plain http to another host, so the
// bearer token would cross the network in the clear.
var ErrCleartextURL = errors.New("the server's URL is http:// to another host: the token would cross the network in the clear")

// CheckBaseURL refuses a URL the token may not be sent to: anything but
// https, or http to a loopback address.
func CheckBaseURL(base string) error {
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return fmt.Errorf("%q is not an absolute URL", base)
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		h := u.Hostname()
		if h == "localhost" {
			return nil
		}
		if ip, err := netip.ParseAddr(h); err == nil && ip.Unmap().IsLoopback() {
			return nil
		}
		return ErrCleartextURL
	}
	return fmt.Errorf("%q is not an http or https URL", base)
}

// RunE2E runs the end-to-end check, recording results and a timeline in r.
func RunE2E(ctx context.Context, r *Report, o E2E) {
	if err := CheckBaseURL(o.BaseURL); err != nil {
		r.Fail(e2eGroup, "url", "pass -url with the server's https URL, or run on the server's host so IRI_LISTEN is reached over loopback", "%s: %v", o.BaseURL, err)
		return
	}
	if o.Client == nil {
		o.Client = &http.Client{Timeout: 60 * time.Second}
	}
	if o.Deadline <= 0 {
		o.Deadline = 10 * time.Minute
	}
	if o.Poll <= 0 {
		o.Poll = time.Second
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	ctx, cancel := context.WithTimeout(ctx, o.Deadline)
	defer cancel()
	x := &e2eRun{o: o, r: r, start: o.Now()}
	defer x.cleanupTasks(context.WithoutCancel(ctx))
	x.run(ctx)
}

func (x *e2eRun) step(format string, args ...any) { x.r.step(x.start, x.o.Now(), format, args...) }

func (x *e2eRun) run(ctx context.Context) {
	o := x.o
	var who struct {
		Username string `json:"username"`
	}
	code, body, err := x.call(ctx, http.MethodGet, "/account/whoami", nil, &who)
	if err != nil || code != http.StatusOK || who.Username == "" {
		x.r.Fail(e2eGroup, "token", "the token must be one a provider in IRI_AUTH_PROVIDERS accepts and maps to a local user; `serve -debug` logs why a token is refused",
			"GET /account/whoami: %s", describe(code, body, err))
		return
	}
	x.step("token accepted for local user %s", who.Username)
	x.r.Pass(e2eGroup, "token", "the server maps the token to %s", who.Username)

	dir := o.Dir
	if dir == "" {
		base := strings.ReplaceAll(o.Filesystem.UserPath, "%u", who.Username)
		dir = path.Join(base, "iri-self-test-"+nonce())
	}
	if _, ok := x.task(ctx, "mkdir", map[string]any{"path": dir, "parent": true}); !ok {
		return
	}
	x.r.Pass(e2eGroup, "mkdir", "made %s with a filesystem task", dir)
	defer x.removeDir(context.WithoutCancel(ctx), dir)

	marker := "iri self-test " + nonce()
	spec := map[string]any{
		"name":        "iri-self-test",
		"executable":  "/bin/sh",
		"arguments":   []string{"-c", "echo '" + marker + "'"},
		"directory":   dir,
		"stdout_path": "out.txt",
		"stderr_path": "err.txt",
		"resources":   map[string]any{"node_count": 1, "process_count": 1, "memory": 64 << 20},
		"attributes":  map[string]any{"duration": 600},
	}
	var job struct {
		ID string `json:"id"`
	}
	code, body, err = x.call(ctx, http.MethodPost, "/compute/job/"+o.Compute.ID, spec, &job)
	if err != nil || !success(code) || job.ID == "" {
		x.r.Fail(e2eGroup, "submit", "the response names the cause; the server's log has the detail", "POST /compute/job/%s: %s", o.Compute.ID, describe(code, body, err))
		return
	}
	x.step("job %s submitted to %s", job.ID, o.Compute.Name)
	x.r.Pass(e2eGroup, "submit", "job %s submitted to resource %s", job.ID, o.Compute.Name)

	state, msg, ok := x.follow(ctx, job.ID)
	if !ok {
		return
	}
	if state != "completed" {
		x.r.Fail(e2eGroup, "job", "read the job's hold reason or exit code in the status above; on a CE, the batch system's record", "job %s ended %s: %s", job.ID, state, msg)
		return
	}
	x.r.Pass(e2eGroup, "job", "job %s completed in %s", job.ID, x.o.Now().Sub(x.start).Round(time.Second))

	res, ok := x.task(ctx, "download", map[string]any{"path": path.Join(dir, "out.txt")})
	if !ok {
		return
	}
	s, _ := res.(string)
	got, err := base64.StdEncoding.DecodeString(s)
	switch {
	case err != nil:
		x.r.Fail(e2eGroup, "output", "", "the download task's output is not base64: %v", err)
	case strings.TrimSpace(string(got)) != marker:
		x.r.Fail(e2eGroup, "output", "the job's stdout must reach stdout_path on the schedd's host (on a CE, the shared filesystem)",
			"stdout is %q, want %q", strings.TrimSpace(string(got)), marker)
	default:
		x.step("stdout downloaded and matches")
		x.r.Pass(e2eGroup, "output", "the job's stdout, downloaded through a filesystem task, is %q", marker)
	}
}

// follow polls the job until it is terminal, adding each state change to
// the timeline. It returns the final state and message, or false when the
// deadline passed (the job is then canceled).
func (x *e2eRun) follow(ctx context.Context, id string) (state, msg string, ok bool) {
	last := ""
	tick := time.NewTicker(x.o.Poll)
	defer tick.Stop()
	for {
		var st struct {
			Status struct {
				State    string `json:"state"`
				Message  string `json:"message"`
				ExitCode *int   `json:"exit_code"`
			} `json:"status"`
		}
		code, body, err := x.call(ctx, http.MethodGet, "/compute/status/"+x.o.Compute.ID+"/"+id, nil, &st)
		if err == nil && code == http.StatusOK {
			s := st.Status.State
			if s != last {
				detail := ""
				if st.Status.Message != "" {
					detail = ": " + st.Status.Message
				}
				if st.Status.ExitCode != nil && st.Status.Message == "" {
					detail += fmt.Sprintf(" (exit code %d)", *st.Status.ExitCode)
				}
				x.step("job %s %s%s", id, s, detail)
				last = s
			}
			switch s {
			case "completed", "failed", "canceled":
				return s, st.Status.Message, true
			}
		} else if code != http.StatusNotFound {
			x.step("status read failed: %s", describe(code, body, err))
		}
		select {
		case <-ctx.Done():
			x.r.Fail(e2eGroup, "job", "see why the job does not run: condor_q -better-analyze on the schedd's host",
				"job %s did not finish within %s (last state %q)", id, x.o.Deadline, last)
			cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			_, _, _ = x.call(cctx, http.MethodDelete, "/compute/cancel/"+x.o.Compute.ID+"/"+id, nil, nil)
			return "", "", false
		case <-tick.C:
		}
	}
}

// task runs a filesystem operation and waits for it, returning the
// result's output.
func (x *e2eRun) task(ctx context.Context, op string, body any) (any, bool) {
	var sub struct {
		TaskID string `json:"task_id"`
	}
	code, raw, err := x.call(ctx, http.MethodPost, "/filesystem/"+op+"/"+x.o.Filesystem.ID, body, &sub)
	if err != nil || !success(code) || sub.TaskID == "" {
		x.r.Fail(e2eGroup, op, "the response names the cause", "POST /filesystem/%s: %s", op, describe(code, raw, err))
		return nil, false
	}
	x.tasks = append(x.tasks, sub.TaskID)
	x.step("%s task %s submitted", op, sub.TaskID)
	last := ""
	tick := time.NewTicker(x.o.Poll / 4)
	defer tick.Stop()
	for {
		var tk struct {
			Status string         `json:"status"`
			Result map[string]any `json:"result"`
		}
		code, raw, err := x.call(ctx, http.MethodGet, "/task/"+url.PathEscape(sub.TaskID), nil, &tk)
		if err == nil && code == http.StatusOK && tk.Status != last {
			x.step("%s task %s %s", op, sub.TaskID, tk.Status)
			last = tk.Status
		}
		switch {
		case err == nil && code == http.StatusOK && tk.Status == "completed":
			return tk.Result["output"], true
		case err == nil && code == http.StatusOK && (tk.Status == "failed" || tk.Status == "canceled"):
			x.r.Fail(e2eGroup, op, "a task is a local-universe job on the schedd's host: check START_LOCAL_UNIVERSE and IRI_TASK_EXECUTABLE there",
				"%s task %s %s: %v", op, sub.TaskID, tk.Status, tk.Result["output"])
			return nil, false
		case err != nil || (code != http.StatusOK && code != http.StatusNotFound):
			x.step("task read failed: %s", describe(code, raw, err))
		}
		select {
		case <-ctx.Done():
			x.r.Fail(e2eGroup, op, "a task is a local-universe job on the schedd's host: `condor_q -constraint IriTask -better-analyze` says why it does not start",
				"%s task %s did not finish (last status %q)", op, sub.TaskID, last)
			return nil, false
		case <-tick.C:
		}
	}
}

func (x *e2eRun) removeDir(ctx context.Context, dir string) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if _, ok := x.task(ctx, "rm", map[string]any{"path": dir}); ok {
		x.r.Pass(e2eGroup, "cleanup", "removed %s", dir)
	}
}

// cleanupTasks deletes the tasks the check made.
func (x *e2eRun) cleanupTasks(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	for _, id := range x.tasks {
		_, _, _ = x.call(ctx, http.MethodDelete, "/task/"+url.PathEscape(id), nil, nil)
	}
	if len(x.tasks) > 0 {
		x.step("deleted %d task(s)", len(x.tasks))
	}
}

// call makes an API request and decodes a 2xx response into out.
func (x *e2eRun) call(ctx context.Context, method, p string, body, out any) (int, []byte, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(x.o.BaseURL, "/")+"/api/v2"+p, rd)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+x.o.Token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := x.o.Client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 100<<20))
	if err != nil {
		return resp.StatusCode, b, err
	}
	if out != nil && success(resp.StatusCode) {
		if err := json.Unmarshal(b, out); err != nil {
			return resp.StatusCode, b, fmt.Errorf("decoding the response: %w", err)
		}
	}
	return resp.StatusCode, b, nil
}

// success reports a 2xx status: submissions answer 201.
func success(code int) bool { return code >= 200 && code < 300 }

// describe summarizes a failed request.
func describe(code int, body []byte, err error) string {
	if err != nil {
		return err.Error()
	}
	var p struct {
		Title  string `json:"title"`
		Detail string `json:"detail"`
	}
	if json.Unmarshal(body, &p) == nil && (p.Detail != "" || p.Title != "") {
		return fmt.Sprintf("HTTP %d: %s", code, strings.TrimSpace(p.Title+" "+p.Detail))
	}
	return fmt.Sprintf("HTTP %d: %s", code, oneLine(body))
}

func nonce() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// ErrNoResource: there is no compute or filesystem resource to test with.
var ErrNoResource = errors.New("the end-to-end check needs a compute resource and a filesystem resource")

// PickResources returns the first compute resource and the filesystem to
// work in: the first whose user path names the user (%u), else the first.
func PickResources(cfg *config.Config) (config.ComputeResource, config.Filesystem, error) {
	if len(cfg.Compute) == 0 || len(cfg.Filesystems) == 0 {
		return config.ComputeResource{}, config.Filesystem{}, ErrNoResource
	}
	fs := cfg.Filesystems[0]
	for _, f := range cfg.Filesystems {
		if strings.Contains(f.UserPath, "%u") {
			fs = f
			break
		}
	}
	return cfg.Compute[0], fs, nil
}
