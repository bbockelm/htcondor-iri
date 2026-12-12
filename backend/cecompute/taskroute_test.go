package cecompute

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"

	"github.com/bbockelm/htcondor-iri/backend/tasks"
)

// routeQueue is a schedd queue in memory for route-check jobs. A job
// starts on the first Find after it is submitted and, unless hold or idle
// is set, runs routeCommand with the fake router tool in a directory of
// its own, exactly as `htcondor-iri ce-route` would on the CE.
type routeQueue struct {
	t    *testing.T
	tool *ExecRouteChecker

	mu      sync.Mutex
	next    int
	jobs    map[int]*routeJob
	submits []string
	users   []string
	edits   []map[string]string
	removed []int
	// hold holds every job; idle never starts one.
	hold, idle bool
}

type routeJob struct {
	tasks.Job
	dir string
}

func newRouteQueue(t *testing.T, tool *ExecRouteChecker) *routeQueue {
	return &routeQueue{t: t, tool: tool, next: 40, jobs: map[int]*routeJob{}}
}

func (q *routeQueue) Submit(_ context.Context, user, submitFile string, files map[string][]byte) (int, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.next++
	dir := q.t.TempDir()
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			return 0, err
		}
	}
	j := &routeJob{dir: dir}
	j.Cluster, j.Owner, j.Status, j.InQueue = q.next, user, 1, true
	for _, line := range strings.Split(submitFile, "\n") {
		if k, v, ok := strings.Cut(line, " = "); ok && k == "MY."+tasks.AttrNonce {
			j.Nonce = strings.Trim(v, `"`)
		}
	}
	q.jobs[j.Cluster] = j
	q.submits = append(q.submits, submitFile)
	q.users = append(q.users, user)
	return j.Cluster, nil
}

func (q *routeQueue) Find(_ context.Context, user string, cluster, proc int, nonce string) (*tasks.Job, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	j, ok := q.jobs[cluster]
	if !ok || proc != 0 || j.Nonce != nonce || j.Owner != user {
		return nil, nil
	}
	if j.Status == 1 && !q.idle {
		switch {
		case q.hold:
			j.Status, j.HoldCode, j.HoldReason = 5, 1, "local universe refused"
		default:
			var args []string
			for _, s := range q.submits {
				if strings.Contains(s, j.Nonce) {
					for _, line := range strings.Split(s, "\n") {
						if v, ok := strings.CutPrefix(line, "arguments = "+RouteCommandName+" "); ok {
							args = []string{v}
						}
					}
				}
			}
			j.ExitCode = routeCommand(context.Background(), args, j.dir, q.tool, &bytes.Buffer{})
			j.Status = 4
		}
	}
	out := j.Job
	return &out, nil
}

func (q *routeQueue) List(context.Context, string, time.Time, int) ([]tasks.Job, error) {
	return nil, errors.New("not used")
}

func (q *routeQueue) Fetch(_ context.Context, user string, cluster, _ int, name string) ([]byte, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	j, ok := q.jobs[cluster]
	if !ok || j.Owner != user {
		return nil, tasks.ErrGone
	}
	b, err := os.ReadFile(filepath.Join(j.dir, name))
	if errors.Is(err, os.ErrNotExist) {
		return nil, tasks.ErrNoFile
	}
	return b, err
}

func (q *routeQueue) Edit(_ context.Context, _ string, _, _ int, attrs map[string]string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.edits = append(q.edits, attrs)
	return nil
}

func (q *routeQueue) Remove(_ context.Context, _ string, cluster, _ int, _ string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.removed = append(q.removed, cluster)
	return nil
}

func probeAd(owner string) *classad.ClassAd {
	ad := classad.New()
	if owner != "" {
		ad.InsertAttrString("Owner", owner)
	}
	ad.InsertAttrString("queue", "debug")
	ad.InsertAttr("RequestCpus", 4)
	return ad
}

func TestTaskRouteCheckerMatch(t *testing.T) {
	cmd, dir := fakeTool(t, string(readTestdata(t, "router_info_match.txt")), "")
	q := newRouteQueue(t, &ExecRouteChecker{Command: cmd})
	rc := &TaskRouteChecker{Queue: q, Poll: time.Millisecond}

	m, err := rc.Match(context.Background(), probeAd("alice"))
	if err != nil {
		t.Fatal(err)
	}
	if m.Route != "Slurm_debug" || m.Candidates != 1 || len(m.Routes) != 2 {
		t.Errorf("match: %+v", m)
	}
	if len(q.submits) != 1 || q.users[0] != "alice" {
		t.Fatalf("submits %d as %v", len(q.submits), q.users)
	}
	sub := q.submits[0]
	for _, want := range []string{
		"universe = local\n", "executable = /usr/sbin/htcondor-iri\n", "transfer_executable = false\n",
		"arguments = ce-route match\n", "transfer_input_files = job.ad\n", "transfer_output_files = route.json\n",
		"MY.IriRouteCheck = true\n", "MY.IriTaskNonce = ",
	} {
		if !strings.Contains(sub, want) {
			t.Errorf("submit file lacks %q:\n%s", want, sub)
		}
	}
	// The task backend must never list a route check as a filesystem task.
	if strings.Contains(sub, tasks.AttrTask+" = ") {
		t.Errorf("route-check job carries %s:\n%s", tasks.AttrTask, sub)
	}
	// The tool saw the would-be job, and was asked to match it.
	args, _ := os.ReadFile(filepath.Join(dir, "args"))
	if !strings.HasPrefix(string(args), "-match-jobs -diagnostic -jobads ") {
		t.Errorf("tool args = %q", args)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "ad"))
	back, err := classad.ParseOld(string(got))
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := back.EvaluateAttrInt("RequestCpus"); n != 4 {
		t.Errorf("ad the tool read: %s", got)
	}
	// Read, then let go.
	if len(q.edits) != 1 || q.edits[0]["LeaveJobInQueue"] != "false" || len(q.removed) != 0 {
		t.Errorf("edits %v removed %v", q.edits, q.removed)
	}
}

func TestTaskRouteCheckerNoMatch(t *testing.T) {
	cmd, _ := fakeTool(t, string(readTestdata(t, "router_info_nomatch.txt")), "")
	rc := &TaskRouteChecker{Queue: newRouteQueue(t, &ExecRouteChecker{Command: cmd}), Poll: time.Millisecond}
	m, err := rc.Match(context.Background(), probeAd("alice"))
	if err != nil || m.Route != "" || len(m.Routes) != 2 {
		t.Errorf("no match: %+v %v", m, err)
	}
}

func TestTaskRouteCheckerRoute(t *testing.T) {
	cmd, dir := fakeTool(t, "", "HostNumber = 2\nRouteName = \"Slurm_debug\"\n")
	q := newRouteQueue(t, &ExecRouteChecker{Command: cmd})
	rc := &TaskRouteChecker{Queue: q, Executable: "/opt/iri/htcondor-iri", Poll: time.Millisecond}
	routed, err := rc.Route(context.Background(), probeAd("bob"))
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := routed.EvaluateAttrInt("HostNumber"); n != 2 {
		t.Errorf("routed HostNumber = %d", n)
	}
	if !strings.Contains(q.submits[0], "arguments = ce-route route\n") || !strings.Contains(q.submits[0], "executable = /opt/iri/htcondor-iri\n") ||
		q.users[0] != "bob" {
		t.Errorf("submit as %v:\n%s", q.users, q.submits[0])
	}
	args, _ := os.ReadFile(filepath.Join(dir, "args"))
	if !strings.HasPrefix(string(args), "-route-jobs ") {
		t.Errorf("tool args = %q", args)
	}

	// No route: no routed ad, and no error.
	cmd, _ = fakeTool(t, "", "")
	rc.Queue = newRouteQueue(t, &ExecRouteChecker{Command: cmd})
	if routed, err := rc.Route(context.Background(), probeAd("bob")); err != nil || routed != nil {
		t.Errorf("no route: %v %v", routed, err)
	}
}

func TestTaskRouteCheckerFailures(t *testing.T) {
	cmd, _ := fakeTool(t, string(readTestdata(t, "router_info_match.txt")), "")
	tool := &ExecRouteChecker{Command: cmd}

	// No Owner: nothing is submitted.
	q := newRouteQueue(t, tool)
	rc := &TaskRouteChecker{Queue: q, Poll: time.Millisecond}
	if _, err := rc.Match(context.Background(), probeAd("")); err == nil || len(q.submits) != 0 {
		t.Errorf("no owner: %v, %d submits", err, len(q.submits))
	}

	// The tool fails on the CE: its error comes back.
	q = newRouteQueue(t, &ExecRouteChecker{Command: "/bin/false"})
	rc = &TaskRouteChecker{Queue: q, Poll: time.Millisecond}
	if _, err := rc.Match(context.Background(), probeAd("alice")); err == nil || !strings.Contains(err.Error(), "/bin/false") {
		t.Errorf("failing tool: %v", err)
	}

	// Held (local universe refused): an error, and the job is removed.
	q = newRouteQueue(t, tool)
	q.hold = true
	rc = &TaskRouteChecker{Queue: q, Poll: time.Millisecond}
	if _, err := rc.Match(context.Background(), probeAd("alice")); err == nil || !strings.Contains(err.Error(), "local universe refused") ||
		len(q.removed) != 1 {
		t.Errorf("held: %v, removed %v", err, q.removed)
	}

	// Never starts: the deadline names START_LOCAL_UNIVERSE, and the job
	// is removed.
	q = newRouteQueue(t, tool)
	q.idle = true
	rc = &TaskRouteChecker{Queue: q, Poll: time.Millisecond, Timeout: 20 * time.Millisecond}
	if _, err := rc.Match(context.Background(), probeAd("alice")); err == nil || !strings.Contains(err.Error(), "START_LOCAL_UNIVERSE") ||
		len(q.removed) != 1 {
		t.Errorf("idle: %v, removed %v", err, q.removed)
	}

	// The caller gives up: its error, and the job is removed.
	q = newRouteQueue(t, tool)
	q.idle = true
	rc = &TaskRouteChecker{Queue: q, Poll: time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := rc.Match(ctx, probeAd("alice")); !errors.Is(err, context.Canceled) || len(q.removed) != 1 {
		t.Errorf("canceled: %v, removed %v", err, q.removed)
	}
}

func TestRouteCommand(t *testing.T) {
	cmd, _ := fakeTool(t, string(readTestdata(t, "router_info_match.txt")), "")
	tool := &ExecRouteChecker{Command: cmd}
	read := func(dir string) RouteResult {
		t.Helper()
		var r RouteResult
		b, err := os.ReadFile(filepath.Join(dir, RouteResultFile))
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(b, &r); err != nil {
			t.Fatal(err)
		}
		return r
	}

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, RouteJobFile), []byte(probeAd("alice").MarshalOld()), 0o644); err != nil {
		t.Fatal(err)
	}
	if code := routeCommand(context.Background(), []string{"match"}, dir, tool, &bytes.Buffer{}); code != 0 {
		t.Fatalf("match exit %d", code)
	}
	if r := read(dir); r.Match == nil || r.Match.Route != "Slurm_debug" || r.Error != "" {
		t.Errorf("match result: %+v", r)
	}
	// Only the result is left beside the input.
	left, _ := filepath.Glob(filepath.Join(dir, "*"))
	if len(left) != 2 {
		t.Errorf("left in the job's directory: %v", left)
	}

	for _, args := range [][]string{nil, {"bogus"}, {"match", "extra"}} {
		var stderr bytes.Buffer
		if code := routeCommand(context.Background(), args, dir, tool, &stderr); code != 1 || read(dir).Error == "" {
			t.Errorf("args %v: exit %d, %s", args, code, stderr.String())
		}
	}
	empty := t.TempDir()
	if code := routeCommand(context.Background(), []string{"match"}, empty, tool, &bytes.Buffer{}); code != 1 ||
		!strings.Contains(read(empty).Error, RouteJobFile) {
		t.Errorf("missing %s: exit %d %+v", RouteJobFile, code, read(empty))
	}
}
