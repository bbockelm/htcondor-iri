//go:build linux || darwin

package compute_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bbockelm/htcondor-iri/backend/jobspec"
	"github.com/bbockelm/htcondor-iri/internal/condortest"
	"github.com/bbockelm/htcondor-iri/test/tokenissuer"
)

// jobDeadline is how long a job may take to reach its final state.
const jobDeadline = 4 * time.Minute

// workDir is alice's directory for the jobs' files, created if missing.
func workDir(t *testing.T, env *condortest.Env, sub ...string) string {
	t.Helper()
	d := filepath.Join(append([]string{env.Home("alice"), "iri-compute"}, sub...)...)
	if err := os.MkdirAll(d, 0o755); err != nil {
		t.Fatal(err)
	}
	return d
}

func shJob(dir, name, script string) map[string]any {
	return map[string]any{
		"name":        name,
		"executable":  "/bin/sh",
		"arguments":   []string{"-c", script},
		"directory":   dir,
		"stdout_path": name + ".out",
		"stderr_path": name + ".err",
		"resources":   map[string]any{"node_count": 1, "process_count": 1, "memory": 64 << 20},
		"attributes":  map[string]any{"duration": 600},
	}
}

// submit posts a job as c, with an Idempotency-Key unless key is empty.
func submit(ctx context.Context, t *testing.T, env *condortest.Env, c *condortest.Client, spec map[string]any, key string) *condortest.Response {
	t.Helper()
	var hdr map[string]string
	if key != "" {
		hdr = map[string]string{"Idempotency-Key": key}
	}
	r, err := c.Do(ctx, http.MethodPost, "/compute/job/"+env.ComputeID, spec, hdr)
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	return r
}

func do(ctx context.Context, t *testing.T, c *condortest.Client, method, path string, body any) *condortest.Response {
	t.Helper()
	r, err := c.Do(ctx, method, path, body, nil)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	return r
}

// jobAttrs reads attributes of a job from the queue, else htcondordb's
// history. A job that has just left the queue can take a moment to reach
// htcondordb's history: it waits up to a minute for the job to be in one
// of them.
func jobAttrs(ctx context.Context, t *testing.T, env *condortest.Env, id string, attrs ...string) map[string]string {
	t.Helper()
	var v map[string]string
	err := condortest.Poll(ctx, time.Minute, 250*time.Millisecond, func(ctx context.Context) (bool, error) {
		var where string
		var err error
		v, where, err = env.JobAttrs(ctx, id, attrs...)
		if err == nil && where == "" {
			err = fmt.Errorf("job %s is in neither the queue nor htcondordb's history", id)
		}
		return err == nil, err
	})
	if err != nil {
		t.Logf("reading %v of job %s: %v", attrs, id, err)
	}
	if v == nil {
		v = map[string]string{}
	}
	return v
}

// TestCompute is a job's life through the API, in order: submit with an
// Idempotency-Key, replays, another user's view, the mapping service,
// failing, long and unmatchable jobs, update, cancel, final states, recent
// and historical reads, and a replay once the job is only in htcondordb's
// history.
func TestCompute(t *testing.T) {
	t.Parallel()
	env := condortest.Get(t)
	ck := condortest.NewChecks(t)
	ctx := context.Background()
	alice, bob := env.Client("alice"), env.Client("bob")
	dir := workDir(t, env)

	var res []map[string]any
	r := do(ctx, t, alice, http.MethodGet, "/compute/resources", nil)
	err := r.Decode(&res)
	if !ck.Check("resources", err == nil && len(res) == 1 && condortest.Str(res[0], "id") == env.ComputeID,
		"%d %v: %d resources, compute resource %s", r.Status, err, len(res), env.ComputeID) {
		ck.Done(1)
		return
	}
	rid := env.ComputeID
	jobPath := "/compute/job/" + rid
	statusPath := func(id string) string { return "/compute/status/" + rid + "/" + id }
	cancelPath := func(id string) string { return "/compute/cancel/" + rid + "/" + id }

	key := fmt.Sprintf("compute-it-%d", time.Now().UnixNano())

	// Submit as alice with a key: a miss, owned by alice, tagged.
	okSpec := shJob(dir, "ok", "echo hello from the compute test")
	t0 := time.Now()
	r = submit(ctx, t, env, alice, okSpec, key)
	okID := condortest.Str(r.JSON(), "id")
	ck.Check("submit-miss", r.Status == 200 && okID != "" && r.Header.Get("Idempotency-Key-Reply") == "miss",
		"%d id=%s reply=%q in %s", r.Status, okID, r.Header.Get("Idempotency-Key-Reply"), time.Since(t0).Round(time.Millisecond))
	a := jobAttrs(ctx, t, env, okID, "Owner", "IriJob", "IdempotencyKey")
	ck.Check("owner", a["Owner"] == "alice" && a["IriJob"] == "true" && a["IdempotencyKey"] == key,
		"Owner=%s IriJob=%s IdempotencyKey=%s", a["Owner"], a["IriJob"], a["IdempotencyKey"])

	// The same key and body: a hit naming the same job.
	r = submit(ctx, t, env, alice, okSpec, key)
	ck.Check("idempotency-hit", r.Status == 200 && condortest.Str(r.JSON(), "id") == okID && r.Header.Get("Idempotency-Key-Reply") == "hit",
		"%d id=%s reply=%q", r.Status, condortest.Str(r.JSON(), "id"), r.Header.Get("Idempotency-Key-Reply"))

	// The same key, another body: 422.
	r = submit(ctx, t, env, alice, shJob(dir, "ok", "echo something else"), key)
	ck.Check("idempotency-422", r.Status == 422, "%d %s", r.Status, bytes.TrimSpace(r.Body))

	// bob's identical key is his own: a miss, a different job.
	bobHome := env.Home("bob")
	bobSpec := shJob(bobHome, "bob", "true")
	bobSpec["stdout_path"] = filepath.Join(bobHome, "iri-bob.out")
	bobSpec["stderr_path"] = filepath.Join(bobHome, "iri-bob.err")
	r = submit(ctx, t, env, bob, bobSpec, key)
	bobID := condortest.Str(r.JSON(), "id")
	ck.Check("idempotency-other-user", r.Status == 200 && bobID != "" && bobID != okID && r.Header.Get("Idempotency-Key-Reply") == "miss",
		"%d id=%s reply=%q owner=%s", r.Status, bobID, r.Header.Get("Idempotency-Key-Reply"), jobAttrs(ctx, t, env, bobID, "Owner")["Owner"])

	// bob cannot see, list or cancel alice's job.
	rg := do(ctx, t, bob, http.MethodGet, statusPath(okID), nil)
	rc := do(ctx, t, bob, http.MethodDelete, cancelPath(okID), nil)
	rl := do(ctx, t, bob, http.MethodPost, "/compute/status/"+rid+"?historical=true", map[string]any{})
	var bobList []map[string]any
	_ = rl.Decode(&bobList)
	sawAlice := slices.ContainsFunc(bobList, func(j map[string]any) bool { return condortest.Str(j, "id") == okID })
	sawOwn := slices.ContainsFunc(bobList, func(j map[string]any) bool { return condortest.Str(j, "id") == bobID })
	ck.Check("foreign-404", rg.Status == 404 && rc.Status == 404 && rl.Status == 200 && !sawAlice && sawOwn,
		"get=%d cancel=%d list=%d (%d jobs, alice's listed=%v, bob's own just-submitted job listed=%v)",
		rg.Status, rc.Status, rl.Status, len(bobList), sawAlice, sawOwn)

	// A token only the mapping service maps acts as alice: it sees her job.
	// One neither maps is refused. The same for AmSC Keycards from a
	// provider with no project map.
	mint := func(iss *tokenissuer.Issuer, sub, project string) *condortest.Client {
		tok, err := iss.Mint(tokenissuer.Token{Subject: sub, Project: project, Audience: []string{env.URL}, Lifetime: time.Hour})
		if err != nil {
			t.Fatalf("mint: %v", err)
		}
		return env.ClientWithToken(tok)
	}
	rv := do(ctx, t, mint(testIssuer, calloutSubject, ""), http.MethodGet, statusPath(okID), nil)
	ck.Check("mapping-service", rv.Status == 200 && condortest.Str(rv.JSON(), "id") == okID,
		"GET alice's job %s with a token the mapping service maps: %d", okID, rv.Status)
	ru := do(ctx, t, mint(testIssuer, "unmapped-anywhere", ""), http.MethodGet, statusPath(okID), nil)
	ck.Check("mapping-service-unmapped", ru.Status == 401,
		"GET alice's job with a token neither the mapfile nor the mapping service maps: %d", ru.Status)
	rv = do(ctx, t, mint(keycardIssuer, calloutSubject, "physics-lab"), http.MethodGet, statusPath(okID), nil)
	ck.Check("mapping-service-keycard", rv.Status == 200 && condortest.Str(rv.JSON(), "id") == okID,
		"GET alice's job %s with a Keycard the mapping service maps: %d", okID, rv.Status)
	ru = do(ctx, t, mint(keycardIssuer, "unmapped-anywhere", "physics-lab"), http.MethodGet, statusPath(okID), nil)
	ck.Check("mapping-service-keycard-unmapped", ru.Status == 401,
		"GET alice's job with a Keycard the mapping service does not map: %d", ru.Status)

	// A failing job and a long one.
	r = submit(ctx, t, env, alice, shJob(dir, "fail", "echo failing >&2; exit 3"), "")
	failID := condortest.Str(r.JSON(), "id")
	ck.Check("submit-fail-job", r.Status == 200 && failID != "", "%d id=%s", r.Status, failID)
	r = submit(ctx, t, env, alice, shJob(dir, "long", "sleep 600"), "")
	longID := condortest.Str(r.JSON(), "id")
	ck.Check("submit-long-job", r.Status == 200 && longID != "", "%d id=%s", r.Status, longID)

	// A job that cannot match (a petabyte of memory) stays queued: update it.
	stuck := shJob(dir, "stuck", "true")
	stuck["resources"] = map[string]any{"node_count": 1, "process_count": 1, "memory": 1 << 50}
	r = submit(ctx, t, env, alice, stuck, "")
	stuckID := condortest.Str(r.JSON(), "id")
	state := condortest.Str(r.JSON(), "status", "state")
	ck.Check("submit-queued-job", r.Status == 200 && state == "queued", "%d id=%s state=%s", r.Status, stuckID, state)
	upd := shJob(dir, "stuck", "true")
	upd["resources"] = map[string]any{"node_count": 1, "process_count": 1, "memory": 1 << 40}
	r = do(ctx, t, alice, http.MethodPut, jobPath+"/"+stuckID, upd)
	reqMem := jobAttrs(ctx, t, env, stuckID, "RequestMemory")["RequestMemory"]
	ck.Check("update-memory", r.Status == 200 && reqMem == fmt.Sprint((1<<40)>>20), "%d RequestMemory=%s", r.Status, reqMem)
	bad := shJob(dir, "stuck", "false")
	bad["resources"] = upd["resources"]
	r = do(ctx, t, alice, http.MethodPut, jobPath+"/"+stuckID, bad)
	ck.Check("update-unchangeable-501", r.Status == 501, "%d %s", r.Status, bytes.TrimSpace(r.Body))
	r = do(ctx, t, bob, http.MethodPut, jobPath+"/"+stuckID, upd)
	ck.Check("update-foreign-404", r.Status == 404, "%d", r.Status)

	// Cancel the long job once it runs (or while queued).
	r = do(ctx, t, alice, http.MethodDelete, cancelPath(longID), nil)
	ck.Check("cancel", r.Status == 204, "%d %s", r.Status, bytes.TrimSpace(r.Body))
	r = do(ctx, t, alice, http.MethodDelete, cancelPath(stuckID), nil)
	ck.Check("cancel-queued", r.Status == 204, "%d", r.Status)

	t0 = time.Now()
	j, err := alice.WaitJob(ctx, rid, okID, jobDeadline)
	ec, _ := condortest.Num(j, "status", "exit_code")
	ck.Check("completed", err == nil && condortest.Str(j, "status", "state") == "completed" && ec == 0,
		"state=%s exit_code=%v after %s %v", condortest.Str(j, "status", "state"), ec, time.Since(t0).Round(time.Second), err)
	// That the job ran as alice's OS account is checked in Docker
	// (test/env/ap/status-account-test.sh): here every job runs as the
	// account running the test.
	out, err := os.ReadFile(filepath.Join(dir, "ok.out"))
	ck.Check("output", err == nil && strings.TrimSpace(string(out)) == "hello from the compute test", "%q %v", bytes.TrimSpace(out), err)

	t0 = time.Now()
	j, err = alice.WaitJob(ctx, rid, failID, jobDeadline)
	ec, _ = condortest.Num(j, "status", "exit_code")
	ck.Check("failed", err == nil && condortest.Str(j, "status", "state") == "failed" && ec == 3,
		"state=%s exit_code=%v after %s %v", condortest.Str(j, "status", "state"), ec, time.Since(t0).Round(time.Second), err)

	t0 = time.Now()
	j, err = alice.WaitJob(ctx, rid, longID, jobDeadline)
	ck.Check("canceled", err == nil && condortest.Str(j, "status", "state") == "canceled",
		"state=%s message=%q after %s %v", condortest.Str(j, "status", "state"), condortest.Str(j, "status", "message"),
		time.Since(t0).Round(time.Second), err)
	r = do(ctx, t, alice, http.MethodDelete, cancelPath(okID), nil)
	ck.Check("cancel-finished", r.Status == 204, "%d", r.Status)

	// historical=false still returns a just-finished job.
	r = do(ctx, t, alice, http.MethodGet, statusPath(okID)+"?historical=false", nil)
	ck.Check("recent-get", r.Status == 200 && condortest.Str(r.JSON(), "status", "state") == "completed",
		"%d %s", r.Status, condortest.Str(r.JSON(), "status", "state"))
	r = do(ctx, t, alice, http.MethodPost, "/compute/status/"+rid+"?historical=false", map[string]any{})
	var list []map[string]any
	_ = r.Decode(&list)
	var ids []string
	for _, j := range list {
		ids = append(ids, condortest.Str(j, "id"))
	}
	want := []string{okID, failID, longID, stuckID}
	all := true
	for _, id := range want {
		all = all && slices.Contains(ids, id)
	}
	ck.Check("recent-list", r.Status == 200 && all && !slices.Contains(ids, bobID), "%d listed %v, want %v", r.Status, ids, want)

	// A replay after the job left the queue and reached htcondordb's
	// history is still a hit: the guard finds the key there.
	var where string
	err = condortest.Poll(ctx, 2*time.Minute, 500*time.Millisecond, func(ctx context.Context) (bool, error) {
		var err error
		_, where, err = env.JobAttrs(ctx, okID, "ClusterId")
		return where == condortest.InHistory, err
	})
	r = submit(ctx, t, env, alice, okSpec, key)
	ck.Check("idempotency-hit-history", err == nil && r.Status == 200 && condortest.Str(r.JSON(), "id") == okID && r.Header.Get("Idempotency-Key-Reply") == "hit",
		"only in htcondordb history=%v (%v); %d id=%s reply=%q", where == condortest.InHistory, err, r.Status,
		condortest.Str(r.JSON(), "id"), r.Header.Get("Idempotency-Key-Reply"))
	r = do(ctx, t, alice, http.MethodGet, statusPath(okID), nil)
	ck.Check("get-from-history", r.Status == 200 && condortest.Str(r.JSON(), "status", "state") == "completed",
		"%d %s", r.Status, condortest.Str(r.JSON(), "status", "state"))

	r = do(ctx, t, alice, http.MethodGet, statusPath("99999.0"), nil)
	ck.Check("unknown-404", r.Status == 404, "%d", r.Status)
	ck.Done(29)
}

// TestComputeNotebookScript: a notebook-style script the submit language
// cannot carry: a bare executable name, a newline, $(...), and both quote
// kinds.
func TestComputeNotebookScript(t *testing.T) {
	t.Parallel()
	env := condortest.Get(t)
	ck := condortest.NewChecks(t)
	ctx := context.Background()
	alice := env.Client("alice")
	dir := workDir(t, env)

	nb := shJob(dir, "notebook", "")
	nb["executable"] = "bash"
	nb["arguments"] = []string{"-lc", "x=\"it's \\\"quoted\\\"\"\necho \"$(echo sub) $x\" > notebook.txt"}
	r := submit(ctx, t, env, alice, nb, "")
	id := condortest.Str(r.JSON(), "id")
	t0 := time.Now()
	j, err := alice.WaitJob(ctx, env.ComputeID, id, jobDeadline)
	got, rerr := os.ReadFile(filepath.Join(dir, "notebook.txt"))
	ck.Check("notebook-script", r.Status == 200 && err == nil && condortest.Str(j, "status", "state") == "completed" && rerr == nil &&
		strings.TrimSpace(string(got)) == `sub it's "quoted"`,
		"%d id=%s state=%s after %s %v; notebook.txt=%q %v", r.Status, id, condortest.Str(j, "status", "state"),
		time.Since(t0).Round(time.Second), err, bytes.TrimSpace(got), rerr)
	ck.Done(1)
}

// TestComputeTrickyStrings: backslashes and quotes in arguments,
// environment and name; pre_launch and post_launch; a directory with
// non-ASCII.
func TestComputeTrickyStrings(t *testing.T) {
	t.Parallel()
	env := condortest.Get(t)
	ck := condortest.NewChecks(t)
	ctx := context.Background()
	alice := env.Client("alice")
	dir := workDir(t, env, "café")

	trickyArg := `back\slash "q" $HOME 'it' \"`
	envA, envB := `a\b"c\`, "tab\there"
	name := `n\a"me`
	tr := shJob(dir, "tricky", "")
	tr["arguments"] = []string{"-c", `printf '%s|%s|%s\n' "$1" "$A" "$B" >> tricky.txt`, "sh", trickyArg}
	tr["environment"] = map[string]string{"A": envA, "B": envB}
	tr["name"] = name
	tr["pre_launch"] = "echo pre > tricky.txt"
	tr["post_launch"] = "echo post >> tricky.txt"
	r := submit(ctx, t, env, alice, tr, "")
	id := condortest.Str(r.JSON(), "id")
	t0 := time.Now()
	j, err := alice.WaitJob(ctx, env.ComputeID, id, jobDeadline)
	got, rerr := os.ReadFile(filepath.Join(dir, "tricky.txt"))
	wantOut := "pre\n" + trickyArg + "|" + envA + "|" + envB + "\npost\n"
	batch := jobAttrs(ctx, t, env, id, "JobBatchName")["JobBatchName"]
	ck.Check("tricky-strings", r.Status == 200 && err == nil && condortest.Str(j, "status", "state") == "completed" && rerr == nil &&
		string(got) == wantOut && batch == name,
		"%d id=%s state=%s after %s %v; tricky.txt=%q (want %q) %v; JobBatchName=%s", r.Status, id, condortest.Str(j, "status", "state"),
		time.Since(t0).Round(time.Second), err, got, wantOut, rerr, batch)
	ck.Done(1)
}

// TestComputeBackslashes: arguments, environment and name with
// backslashes, one ending each value, and no character the submit file
// cannot carry: they go in the submit file (no IriPending) and reach the
// job, the job ad and its htcondordb history row unchanged.
func TestComputeBackslashes(t *testing.T) {
	t.Parallel()
	env := condortest.Get(t)
	ck := condortest.NewChecks(t)
	ctx := context.Background()
	alice := env.Client("alice")
	dir := workDir(t, env, "backslash")

	args := []string{`%s|%s|%s\n`, `C:\temp\`, `a\\b`, `\`}
	envA, name := `x\y\`, `C:\name\`
	bs := shJob(dir, "backslash", "")
	bs["executable"] = "/usr/bin/printf"
	bs["arguments"] = args
	bs["environment"] = map[string]string{"A": envA}
	bs["name"] = name
	r := submit(ctx, t, env, alice, bs, "")
	id := condortest.Str(r.JSON(), "id")
	j, err := alice.WaitJob(ctx, env.ComputeID, id, jobDeadline)
	got, rerr := os.ReadFile(filepath.Join(dir, "backslash.out"))
	want := args[1] + "|" + args[2] + "|" + args[3] + "\n"
	a := jobAttrs(ctx, t, env, id, "JobBatchName", "Arguments", "Environment", "IriPending")
	wantArgs, wantEnv := jobspec.ArgsV2(args), jobspec.EnvV2([]string{"A"}, map[string]string{"A": envA})
	ck.Check("backslash-strings", r.Status == 200 && err == nil && condortest.Str(j, "status", "state") == "completed" &&
		rerr == nil && string(got) == want && a["JobBatchName"] == name && a["Arguments"] == wantArgs &&
		a["Environment"] == wantEnv && a["IriPending"] == "",
		"%d id=%s state=%s %v; backslash.out=%q (want %q) %v; attrs %q (want Arguments %q Environment %q)",
		r.Status, id, condortest.Str(j, "status", "state"), err, got, want, rerr, a, wantArgs, wantEnv)
	ck.Done(1)
}
