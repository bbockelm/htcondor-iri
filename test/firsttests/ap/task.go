package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
	"testing/fstest"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/webapi/idempotency"
)

// taskSubmit is the task job of DESIGN.md section 4.9 with the stand-in
// fsop script: local universe, the request spooled as request.json, the
// result left in the spool as result.json.
//
// leave_in_queue is condor_submit's own remote-submit default with one day
// instead of ten: the job stays until its output has been fetched
// (StageOutFinish set by TRANSFER_DATA) or for a day, then leaves the queue
// for history by itself.
const taskSubmit = `universe = local
executable = /usr/libexec/iri-firsttest/fsop-test.sh
transfer_executable = false
should_transfer_files = YES
when_to_transfer_output = ON_EXIT
transfer_input_files = request.json
transfer_output_files = result.json
MY.IriTask = true
MY.IriTaskOp = "firsttest"
MY.IriResource = "home"
leave_in_queue = JobStatus == 4 && (time() - ifThenElse(isUndefined(CompletionDate), time(), CompletionDate)) < 86400 && ifThenElse(isUndefined(StageOutFinish), 0, StageOutFinish) < EnteredCurrentStatus
queue
`

// taskRun is one task's outcome and timings.
type taskRun struct {
	Cluster    int            `json:"cluster"`
	Owner      string         `json:"owner"`
	Result     map[string]any `json:"result"`
	Request    string         `json:"request"`
	Files      []string       `json:"sandbox_files"`
	SubmitMS   float64        `json:"submit_ms"`
	SpoolMS    float64        `json:"spool_ms"`
	ResMS      float64        `json:"reschedule_ms"`
	CompleteMS float64        `json:"complete_ms"` // submit start -> JobStatus 4 seen
	FetchMS    float64        `json:"fetch_ms"`
	TotalMS    float64        `json:"total_ms"` // submit start -> result.json read
	StageOut   map[string]any `json:"stage_out,omitempty"`
}

// probeStageOut reports whether the schedd recorded the sandbox download as
// a finished stage-out (StageOutFinish), which condor_submit's remote
// leave_in_queue default -- and ours -- relies on to let the job go. Polls
// for a few seconds: the schedd sets it in the transfer worker's reaper.
func probeStageOut(ctx context.Context, schedd *htcondor.Schedd, cluster int) map[string]any {
	deadline := time.Now().Add(10 * time.Second)
	out := map[string]any{}
	for {
		ads, _, err := schedd.QueryWithOptions(ctx, fmt.Sprintf("ClusterId == %d && ProcId == 0", cluster),
			&htcondor.QueryOptions{Projection: []string{"StageOutStart", "StageOutFinish", "LeaveJobInQueue"}})
		if err != nil || len(ads) == 0 {
			out["error"] = fmt.Sprintf("query: %v (ads %d)", err, len(ads))
			return out
		}
		start, sok := ads[0].EvaluateAttrInt("StageOutStart")
		fin, fok := ads[0].EvaluateAttrInt("StageOutFinish")
		leave, _ := ads[0].EvaluateAttrBool("LeaveJobInQueue")
		out["stage_out_start"], out["stage_out_start_set"] = start, sok
		out["stage_out_finish"], out["stage_out_finish_set"] = fin, fok
		out["leave_job_in_queue"] = leave
		if fok || time.Now().After(deadline) {
			return out
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// cleanupTask lets a task whose result has been read leave the queue.
func cleanupTask(ctx context.Context, schedd *htcondor.Schedd, cluster int, how string) error {
	switch how {
	case "none":
		return nil
	case "edit":
		return schedd.EditJob(ctx, cluster, 0, map[string]string{"LeaveJobInQueue": "false"}, nil)
	case "remove":
		_, err := schedd.RemoveJobsByID(ctx, []string{fmt.Sprintf("%d.0", cluster)}, "task result read")
		return err
	}
	return fmt.Errorf("unknown cleanup %q", how)
}

type taskOptions struct {
	reschedule bool
	poll       time.Duration
	timeout    time.Duration
	key        string // idempotency key; "" = none
	noInput    bool   // request as an argument; SubmitRemote releases the empty spool
	guard      *idempotency.Guard
	actor      string
}

// runTask submits one task job as the caller in ctx, waits for it, and
// reads result.json back from the spool over cedar.
func runTask(ctx context.Context, schedd *htcondor.Schedd, o taskOptions) (*taskRun, error) {
	req := fmt.Sprintf(`{"op":"firsttest","nonce":"%s"}`, nonce())
	submitFile := taskSubmit
	if o.noInput {
		// The request as the script's argument (V2 syntax: "" is a
		// literal double quote, '...' one argument), nothing to spool.
		submitFile = strings.Replace(taskSubmit, "transfer_input_files = request.json\n",
			"arguments = \"'"+strings.ReplaceAll(req, `"`, `""`)+"'\"\n", 1)
	}
	var claim *idempotency.Claim
	if o.guard != nil {
		kctx := ctx
		if o.key != "" {
			kctx = idempotency.WithKey(ctx, o.key)
		}
		var err error
		claim, submitFile, err = o.guard.Begin(kctx, o.actor, submitFile)
		if err != nil {
			return nil, err
		}
		defer claim.Abandon()
	}

	t0 := time.Now()
	cluster, procAds, err := schedd.SubmitRemote(ctx, submitFile)
	if err != nil {
		return nil, fmt.Errorf("SubmitRemote: %w", err)
	}
	claim.Commit(cluster)
	t1 := time.Now()
	if !o.noInput {
		if err := schedd.SpoolJobFilesFromFS(ctx, procAds, fstest.MapFS{"request.json": {Data: []byte(req), Mode: 0o644}}); err != nil {
			return nil, fmt.Errorf("spooling %d: %w", cluster, err)
		}
	}
	t2 := time.Now()
	if o.reschedule {
		if err := schedd.RescheduleWithOptions(ctx, &htcondor.RescheduleOptions{Force: true}); err != nil {
			return nil, fmt.Errorf("reschedule: %w", err)
		}
	}
	t3 := time.Now()
	st, err := waitCompleted(ctx, schedd, cluster, o.poll, o.timeout)
	if err != nil {
		return nil, err
	}
	t4 := time.Now()
	body, files, err := fetchSandboxFile(ctx, schedd, cluster, "result.json")
	if err != nil {
		return nil, err
	}
	t5 := time.Now()
	run := &taskRun{
		Cluster: cluster, Owner: st.Owner, Request: req, Files: files,
		SubmitMS: ms(t1.Sub(t0)), SpoolMS: ms(t2.Sub(t1)), ResMS: ms(t3.Sub(t2)),
		CompleteMS: ms(t4.Sub(t0)), FetchMS: ms(t5.Sub(t4)), TotalMS: ms(t5.Sub(t0)),
	}
	if err := json.Unmarshal(body, &run.Result); err != nil {
		return run, fmt.Errorf("result.json is not JSON: %w: %q", err, body)
	}
	return run, nil
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

// checkTask asserts the identity and round-trip properties of one task.
func checkTask(run *taskRun, wantUser string, wantUID int) (bool, map[string]any) {
	var reqObj, gotReq any
	_ = json.Unmarshal([]byte(run.Request), &reqObj)
	gotReq = run.Result["request"]
	reqJSON, _ := json.Marshal(reqObj)
	gotJSON, _ := json.Marshal(gotReq)
	uid, _ := run.Result["uid"].(float64)
	user, _ := run.Result["user"].(string)
	checks := map[string]any{
		"owner_is_user":      run.Owner == wantUser,
		"ran_with_user_uid":  int(uid) == wantUID,
		"ran_as_user_name":   user == wantUser,
		"request_round_trip": string(reqJSON) == string(gotJSON),
	}
	ok := true
	for _, v := range checks {
		ok = ok && v.(bool)
	}
	return ok, checks
}

func cmdTask(args []string) error {
	fs := flag.NewFlagSet("task", flag.ExitOnError)
	userName := fs.String("user", "alice", "user whose token to act with")
	n := fs.Int("n", 1, "number of sequential tasks")
	noResched := fs.Bool("no-reschedule", false, "skip the reschedule after each submit")
	poll := fs.Duration("poll", 50*time.Millisecond, "job status poll interval")
	timeout := fs.Duration("timeout", 120*time.Second, "per-task completion deadline")
	testName := fs.String("test", "a", "test label for the RESULT line")
	key := fs.String("key", "", "idempotency key to stamp (test a)")
	waitHistory := fs.Bool("wait-gone", false, "after the fetch, wait for the job to leave the queue")
	noInput := fs.Bool("no-input", false, "pass the request as an argument instead of a spooled request.json")
	cleanup := fs.String("cleanup", "edit", "after the fetch: edit (LeaveJobInQueue = false), remove, or none")
	_ = fs.Parse(args)

	ctx := context.Background()
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	tok, err := readToken(*userName)
	if err != nil {
		return err
	}
	uid, err := lookupUID(*userName)
	if err != nil {
		return err
	}
	ctx, sec, err := tokenContext(ctx, tok)
	if err != nil {
		return err
	}
	schedd, _, err := locateSchedd(ctx, cfg)
	if err != nil {
		return err
	}
	o := taskOptions{reschedule: !*noResched, poll: *poll, timeout: *timeout, noInput: *noInput}
	if *key != "" {
		o.guard = idempotency.NewGuard(idempotency.Config{Mode: idempotency.ModeQueue}, queueOnly{schedd})
		o.key = *key
		o.actor = *userName + "@" + param(cfg, "UID_DOMAIN")
	}

	var runs []*taskRun
	var failures []string
	allOK := true
	for i := 0; i < *n; i++ {
		run, err := runTask(ctx, schedd, o)
		if err != nil {
			failures = append(failures, err.Error())
			allOK = false
			break
		}
		if *n == 1 {
			run.StageOut = probeStageOut(ctx, schedd, run.Cluster)
		}
		if err := cleanupTask(ctx, schedd, run.Cluster, *cleanup); err != nil {
			failures = append(failures, err.Error())
			allOK = false
		}
		ok, checks := checkTask(run, *userName, uid)
		if !ok {
			allOK = false
			failures = append(failures, fmt.Sprintf("task %d.0 checks: %v", run.Cluster, checks))
		}
		runs = append(runs, run)
	}

	details := map[string]any{
		"process_uid":         os.Getuid(),
		"client_auth_methods": methodNames(sec.AuthMethods),
		"reschedule":          !*noResched,
		"poll_ms":             ms(*poll),
		"requested":           *n,
		"completed":           len(runs),
		"failures":            failures,
		"schedd":              schedd.Address(),
		"first_cluster":       0,
		"last_cluster":        0,
		"idempotency_key":     *key,
	}
	if len(runs) > 0 {
		details["first_cluster"] = runs[0].Cluster
		details["last_cluster"] = runs[len(runs)-1].Cluster
	}
	if *n == 1 && len(runs) == 1 {
		_, checks := checkTask(runs[0], *userName, uid)
		details["run"] = runs[0]
		details["checks"] = checks
		if *waitHistory {
			d, err := waitGone(ctx, schedd, runs[0].Cluster, 200*time.Millisecond, 180*time.Second)
			details["left_queue_after_fetch_ms"] = ms(d)
			if err != nil {
				allOK = false
				failures = append(failures, err.Error())
				details["failures"] = failures
			}
		}
	}
	if len(runs) > 1 {
		details["total_ms"] = stats(runs, func(r *taskRun) float64 { return r.TotalMS })
		details["complete_ms"] = stats(runs, func(r *taskRun) float64 { return r.CompleteMS })
		details["submit_ms"] = stats(runs, func(r *taskRun) float64 { return r.SubmitMS })
		details["spool_ms"] = stats(runs, func(r *taskRun) float64 { return r.SpoolMS })
		details["reschedule_ms"] = stats(runs, func(r *taskRun) float64 { return r.ResMS })
		details["fetch_ms"] = stats(runs, func(r *taskRun) float64 { return r.FetchMS })
		all := make([]float64, len(runs))
		for i, r := range runs {
			all[i] = r.TotalMS
		}
		details["all_total_ms"] = all
	}
	summary := fmt.Sprintf("%d/%d tasks ran as %s and returned result.json over cedar", len(runs), *n, *userName)
	emit(result{Test: *testName, Status: verdict(allOK && len(runs) == *n), Summary: summary, Details: details})
	return nil
}

// stats is median/p95/min/max/mean of f over runs.
func stats(runs []*taskRun, f func(*taskRun) float64) map[string]float64 {
	v := make([]float64, len(runs))
	sum := 0.0
	for i, r := range runs {
		v[i] = f(r)
		sum += v[i]
	}
	sort.Float64s(v)
	return map[string]float64{
		"n": float64(len(v)), "min": v[0], "max": v[len(v)-1], "mean": sum / float64(len(v)),
		"median": percentile(v, 50), "p95": percentile(v, 95),
	}
}

// percentile by nearest rank on sorted v.
func percentile(v []float64, p float64) float64 {
	rank := int(math.Ceil(p / 100 * float64(len(v))))
	if rank < 1 {
		rank = 1
	}
	return v[rank-1]
}
