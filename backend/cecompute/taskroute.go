package cecompute

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/PelicanPlatform/classad/classad"

	"github.com/bbockelm/htcondor-iri/backend/tasks"
	"github.com/bbockelm/htcondor-iri/internal/ratelimit"
)

// Files and attributes of a route-check job (the off-host route check).
const (
	// RouteJobFile is the would-be job ad, spooled in.
	RouteJobFile = "job.ad"
	// RouteResultFile is the route check's RouteResult, transferred out.
	RouteResultFile = "route.json"
	// AttrRouteCheck is true on every route-check job.
	AttrRouteCheck = "IriRouteCheck"
	// RouteCommandName is the htcondor-iri subcommand a route-check job
	// runs: `htcondor-iri ce-route match|route`.
	RouteCommandName = "ce-route"
	// RouterInfoPath is the tool a route-check job runs on the CE.
	RouterInfoPath = "/usr/bin/condor_ce_job_router_info"
)

// RouteResult is what a route-check job writes to RouteResultFile.
type RouteResult struct {
	// Match is the router's answer to `match`.
	Match *RouteMatch `json:"match,omitempty"`
	// Routed is the routed job ad (old ClassAd syntax) for `route`; ""
	// when no route matches.
	Routed string `json:"routed,omitempty"`
	// Error is why the check failed.
	Error string `json:"error,omitempty"`
}

// RouteCommand is `htcondor-iri ce-route match|route`, run in a route-check
// job's working directory on the CE: it reads RouteJobFile, asks the CE's
// JobRouter, and writes RouteResultFile. It returns the exit status: 0 when
// the router answered, 1 otherwise.
func RouteCommand(args []string) int {
	return routeCommand(context.Background(), args, ".", &ExecRouteChecker{
		Command: RouterInfoPath,
		Env:     []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin"},
	}, os.Stderr)
}

func routeCommand(ctx context.Context, args []string, dir string, rc *ExecRouteChecker, stderr io.Writer) int {
	res, err := runRoute(ctx, args, dir, rc)
	if err != nil {
		res = RouteResult{Error: err.Error()}
		fmt.Fprintf(stderr, "%s: %v\n", RouteCommandName, err)
	}
	data, merr := json.Marshal(res)
	if merr == nil {
		tmp := filepath.Join(dir, RouteResultFile+".tmp")
		if merr = os.WriteFile(tmp, append(data, '\n'), 0o644); merr == nil {
			merr = os.Rename(tmp, filepath.Join(dir, RouteResultFile))
		}
	}
	if merr != nil {
		fmt.Fprintf(stderr, "%s: writing %s: %v\n", RouteCommandName, RouteResultFile, merr)
		return 1
	}
	if err != nil {
		return 1
	}
	return 0
}

func runRoute(ctx context.Context, args []string, dir string, rc *ExecRouteChecker) (RouteResult, error) {
	if len(args) != 1 || (args[0] != "match" && args[0] != "route") {
		return RouteResult{}, fmt.Errorf("usage: %s match|route", RouteCommandName)
	}
	b, err := os.ReadFile(filepath.Join(dir, RouteJobFile))
	if err != nil {
		return RouteResult{}, fmt.Errorf("reading %s: %w", RouteJobFile, err)
	}
	ad, err := classad.ParseOld(string(b))
	if err != nil {
		return RouteResult{}, fmt.Errorf("parsing %s: %w", RouteJobFile, err)
	}
	c := *rc
	if c.TempDir == "" {
		c.TempDir = dir
	}
	if args[0] == "match" {
		m, err := c.Match(ctx, ad)
		if err != nil {
			return RouteResult{}, err
		}
		return RouteResult{Match: &m}, nil
	}
	routed, err := c.Route(ctx, ad)
	if err != nil {
		return RouteResult{}, err
	}
	if routed == nil {
		return RouteResult{}, nil
	}
	return RouteResult{Routed: routed.MarshalOld()}, nil
}

// TaskRouteChecker is the RouteChecker for the off-host topology, where
// condor_ce_job_router_info is not on the server's host: each check is a
// local-universe job on the CE, submitted as the would-be job's Owner,
// that runs `htcondor-iri ce-route`. The CE's START_LOCAL_UNIVERSE must
// admit it (AttrRouteCheck, the installed binary, `ce-route match` or
// `ce-route route`).
type TaskRouteChecker struct {
	// Queue submits and reads the route-check job.
	Queue tasks.Queue
	// Executable is htcondor-iri on the CE. Default /usr/sbin/htcondor-iri.
	Executable string
	// Timeout bounds one check, from submit to result. Default 60 seconds.
	Timeout time.Duration
	// Poll is the interval between reads of the job. Default 250 ms.
	Poll time.Duration
	// Logger receives cleanup failures. nil means slog.Default().
	Logger *slog.Logger
}

var _ RouteChecker = (*TaskRouteChecker)(nil)

// Match implements RouteChecker.
func (t *TaskRouteChecker) Match(ctx context.Context, ad *classad.ClassAd) (RouteMatch, error) {
	res, err := t.run(ctx, "match", ad)
	if err != nil {
		return RouteMatch{}, err
	}
	if res.Match == nil {
		return RouteMatch{}, errors.New("the route-check job wrote no match")
	}
	return *res.Match, nil
}

// Route implements RouteChecker.
func (t *TaskRouteChecker) Route(ctx context.Context, ad *classad.ClassAd) (*classad.ClassAd, error) {
	res, err := t.run(ctx, "route", ad)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(res.Routed) == "" {
		return nil, nil
	}
	routed, err := classad.ParseOld(res.Routed)
	if err != nil {
		return nil, fmt.Errorf("reading the routed job ad: %w", err)
	}
	return routed, nil
}

// heldRouteCheckLifetime is how long a held route-check job stays in the
// queue; routeCheckRetention, how long a finished one waits for its
// result to be read.
const (
	heldRouteCheckLifetime = 10 * time.Minute
	routeCheckRetention    = time.Hour
)

func (t *TaskRouteChecker) submitFile(op, nonce string) string {
	exe := t.Executable
	if exe == "" {
		exe = "/usr/sbin/htcondor-iri"
	}
	var b strings.Builder
	line := func(format string, a ...any) { fmt.Fprintf(&b, format+"\n", a...) }
	line("universe = local")
	line("executable = %s", exe)
	line("transfer_executable = false")
	line("arguments = %s %s", RouteCommandName, op)
	line("should_transfer_files = YES")
	line("when_to_transfer_output = ON_EXIT")
	line("transfer_input_files = %s", RouteJobFile)
	line("transfer_output_files = %s", RouteResultFile)
	line("MY.%s = true", AttrRouteCheck)
	line("MY.%s = %q", tasks.AttrNonce, nonce)
	line("leave_in_queue = JobStatus == 4 && (time() - ifThenElse(isUndefined(CompletionDate), time(), CompletionDate)) < %d",
		int64(routeCheckRetention/time.Second))
	line("periodic_remove = JobStatus == 5 && (time() - EnteredCurrentStatus) > %d", int64(heldRouteCheckLifetime/time.Second))
	line("queue")
	return b.String()
}

func (t *TaskRouteChecker) run(ctx context.Context, op string, ad *classad.ClassAd) (RouteResult, error) {
	if t.Queue == nil {
		return RouteResult{}, errors.New("no schedd to run the route check on")
	}
	owner, ok := ad.EvaluateAttrString("Owner")
	if !ok || owner == "" {
		return RouteResult{}, errors.New("the job has no Owner to run the route check as")
	}
	log := t.Logger
	if log == nil {
		log = slog.Default()
	}
	timeout, poll := t.Timeout, t.Poll
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	if poll <= 0 {
		poll = 250 * time.Millisecond
	}
	nb := make([]byte, 16)
	if _, err := rand.Read(nb); err != nil {
		return RouteResult{}, err
	}
	nonce := hex.EncodeToString(nb)

	cluster, err := t.Queue.Submit(ctx, owner, t.submitFile(op, nonce),
		map[string][]byte{RouteJobFile: []byte(ad.MarshalOld() + "\n")})
	if err != nil {
		return RouteResult{}, fmt.Errorf("submitting the route-check job as %s: %w", owner, err)
	}
	id := fmt.Sprintf("%d.0", cluster)
	// remove takes the job away on every path that does not read its
	// result; it runs on a context of its own, since ctx may be done.
	remove := func(reason string) {
		rctx, cancel := context.WithTimeout(ratelimit.Cleanup(context.WithoutCancel(ctx)), 10*time.Second)
		defer cancel()
		if err := t.Queue.Remove(rctx, owner, cluster, 0, reason); err != nil && !errors.Is(err, tasks.ErrGone) {
			log.WarnContext(ctx, "route-check job not removed", "job", id, "error", err)
		}
	}

	wctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	tick := time.NewTicker(poll)
	defer tick.Stop()
	last := 0
	for {
		j, err := t.Queue.Find(wctx, owner, cluster, 0, nonce)
		switch {
		case err != nil && wctx.Err() == nil:
			log.DebugContext(ctx, "reading the route-check job", "job", id, "error", err)
		case j != nil:
			last = j.Status
			switch j.Status {
			case 4:
				return t.result(ctx, owner, j, remove)
			case 3:
				return RouteResult{}, fmt.Errorf("route-check job %s was removed: %s", id, j.RemoveReason)
			case 5:
				if j.HoldCode != 16 {
					remove("route check held")
					return RouteResult{}, fmt.Errorf("route-check job %s was held: %s", id, j.HoldReason)
				}
			}
		}
		select {
		case <-wctx.Done():
			remove("route check timed out")
			if ctx.Err() != nil {
				return RouteResult{}, ctx.Err()
			}
			if last == 1 || last == 0 {
				return RouteResult{}, fmt.Errorf("route-check job %s did not start within %s: the CE's START_LOCAL_UNIVERSE must admit it", id, timeout)
			}
			return RouteResult{}, fmt.Errorf("route-check job %s did not finish within %s (status %d)", id, timeout, last)
		case <-tick.C:
		}
	}
}

// result reads a finished route-check job's RouteResultFile and lets the
// job go.
func (t *TaskRouteChecker) result(ctx context.Context, owner string, j *tasks.Job, remove func(string)) (RouteResult, error) {
	id := fmt.Sprintf("%d.%d", j.Cluster, j.Proc)
	raw, err := t.Queue.Fetch(ctx, owner, j.Cluster, j.Proc, RouteResultFile)
	if err != nil {
		remove("route check result unreadable")
		return RouteResult{}, fmt.Errorf("reading the result of route-check job %s (exit code %d): %w", id, j.ExitCode, err)
	}
	if err := t.Queue.Edit(ctx, owner, j.Cluster, j.Proc, map[string]string{"LeaveJobInQueue": "false"}); err != nil && !errors.Is(err, tasks.ErrGone) {
		remove("route check finished")
	}
	var res RouteResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return RouteResult{}, fmt.Errorf("route-check job %s wrote an unreadable result: %w", id, err)
	}
	if res.Error != "" {
		return RouteResult{}, fmt.Errorf("route-check job %s: %s", id, res.Error)
	}
	return res, nil
}
