package selftest

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	htcondor "github.com/htcondor/golang-htcondor"

	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/store"
)

// Thresholds.
const (
	// MirrorLagWarn is the htcondordb lag above which the check warns.
	MirrorLagWarn = 30 * time.Second
	// RecommendedFlushDelay is SCHEDD_JOB_QUEUE_LOG_FLUSH_DELAY's
	// recommended value.
	RecommendedFlushDelay = 1
)

func checkBackend(ctx context.Context, r *Report, e *Env) {
	cfg := e.Config
	if e.Schedd == nil {
		why := "no schedd connection"
		if e.ConnErr != nil {
			why += ": " + e.ConnErr.Error()
		}
		r.Fail("schedd", "reachable", connFix(cfg), "%s", why)
	} else {
		checkSchedd(ctx, r, e)
	}
	checkMirror(ctx, r, e)
	checkTableOwners(ctx, r, e)
	if cfg.Backend == config.BackendCE {
		checkCE(ctx, r, e)
	}
}

func connFix(cfg *config.Config) string {
	if cfg.Topology == config.TopologyRemote {
		return "set IRI_SCHEDD_NAME and COLLECTOR_HOST (or IRI_SCHEDD_ADDRESS) in the server's own configuration"
	}
	return "co-located, run as root on the schedd's host so the signing key in SEC_PASSWORD_DIRECTORY can be read; check COLLECTOR_HOST, TRUST_DOMAIN and UID_DOMAIN"
}

func checkSchedd(ctx context.Context, r *Report, e *Env) {
	cfg := e.Config
	tctx, cancel := e.timeout(ctx)
	defer cancel()
	user, err := e.Schedd.Ping(tctx)
	if err != nil {
		fix := "check that the schedd runs and accepts IDTOKENS for READ and WRITE (on a CE, the IDTOKENS drop-in)"
		if cfg.Topology == config.TopologyRemote {
			fix = "the schedd must accept SCITOKENS for READ and WRITE, fetch " + cfg.Issuer.URL +
				"/.well-known/openid-configuration over HTTPS, and map the issuer (`htcondor-iri issuer schedd-config`)"
		}
		r.Fail("schedd", "reachable", fix, "the schedd does not answer as %s: %v", cfg.ServiceUser, err)
	} else {
		local, _, _ := strings.Cut(user, "@")
		if local != cfg.ServiceUser {
			fix := "the server's token must map to its own account; a schedd that maps it to another identity authorizes the server as that identity"
			if cfg.Topology == config.TopologyRemote {
				fix = "the schedd's CERTIFICATE_MAPFILE must map the issuer: `htcondor-iri issuer schedd-config -mapfile-line` prints the line"
			}
			r.Fail("schedd", "identity", fix, "the schedd mapped the server's credential to %q, not %s@<domain>", user, cfg.ServiceUser)
		} else {
			r.Pass("schedd", "reachable", "the schedd answers at READ and maps the server to %s", user)
		}
	}

	name, version, err := e.Schedd.Version(tctx)
	switch {
	case err != nil:
		r.Warn("schedd", "version", "check that the schedd advertises to COLLECTOR_HOST", "the schedd's collector ad was not found: %v", err)
	default:
		r.Pass("schedd", "version", "%s runs %s", name, version)
	}

	v, ok, err := e.Schedd.ConfigVal(tctx, "SCHEDD_JOB_QUEUE_LOG_FLUSH_DELAY")
	fixFlush := fmt.Sprintf("set SCHEDD_JOB_QUEUE_LOG_FLUSH_DELAY = %d on the schedd's host and condor_reconfig, so htcondordb sees state changes within about a second", RecommendedFlushDelay)
	switch n, perr := strconv.Atoi(strings.TrimSpace(v)); {
	case err != nil:
		r.Warn("schedd", "flush-delay", "the schedd must answer DC_CONFIG_VAL at READ", "could not ask the schedd: %v", err)
	case !ok:
		r.Warn("schedd", "flush-delay", fixFlush, "SCHEDD_JOB_QUEUE_LOG_FLUSH_DELAY is unset (default 5 s): job states reach htcondordb up to 5 s late")
	case perr != nil || n > RecommendedFlushDelay:
		r.Warn("schedd", "flush-delay", fixFlush, "SCHEDD_JOB_QUEUE_LOG_FLUSH_DELAY = %s: job states reach htcondordb up to %s s late", v, v)
	default:
		r.Pass("schedd", "flush-delay", "SCHEDD_JOB_QUEUE_LOG_FLUSH_DELAY = %s", v)
	}

	checkLocalUniverse(tctx, r, e)
}

// taskAd is the job ad of a task job, as the tasks backend submits it.
func taskAd(exe, owner string) (*classad.ClassAd, error) {
	return submitAd(fmt.Sprintf(`universe = local
executable = %s
transfer_executable = false
arguments = fsop ls
should_transfer_files = YES
when_to_transfer_output = ON_EXIT
transfer_input_files = request.json
transfer_output_files = result.json
MY.IriTask = true
MY.IriTaskOp = "ls"
queue
`, exe), owner)
}

// routeCheckAd is the job ad of an off-host CE's route-check job.
func routeCheckAd(exe, owner string) (*classad.ClassAd, error) {
	return submitAd(fmt.Sprintf(`universe = local
executable = %s
transfer_executable = false
arguments = ce-route match
should_transfer_files = YES
when_to_transfer_output = ON_EXIT
transfer_input_files = job.ad
transfer_output_files = route.json
MY.IriRouteCheck = true
queue
`, exe), owner)
}

// otherLocalAd is a user's own local-universe job.
func otherLocalAd(owner string) (*classad.ClassAd, error) {
	return submitAd("universe = local\nexecutable = /bin/sh\narguments = -c id\nqueue\n", owner)
}

func submitAd(file, owner string) (*classad.ClassAd, error) {
	sf, err := htcondor.ParseSubmitFile(strings.NewReader(file))
	if err != nil {
		return nil, err
	}
	ad, err := sf.MakeJobAd(htcondor.JobID{Cluster: 1, Proc: 0}, nil)
	if err != nil {
		return nil, err
	}
	ad.InsertAttrString("Owner", owner)
	return ad, nil
}

// evalStartLocal evaluates START_LOCAL_UNIVERSE with job as TARGET and an
// idle schedd as MY.
func evalStartLocal(expr string, job *classad.ClassAd) (bool, error) {
	ex, err := classad.ParseExprOld(expr)
	if err != nil {
		if ex, err = classad.ParseExpr(expr); err != nil {
			return false, fmt.Errorf("START_LOCAL_UNIVERSE does not parse: %w", err)
		}
	}
	my := classad.New()
	for _, a := range []string{"TotalLocalJobsRunning", "TotalLocalJobsIdle", "TotalSchedulerJobsRunning", "TotalSchedulerJobsIdle"} {
		my.InsertAttr(a, int64(0))
	}
	v := my.EvaluateExprWithTarget(ex, job)
	if !v.IsBool() {
		return false, nil
	}
	b, _ := v.BoolValue()
	return b, nil
}

// checkLocalUniverse evaluates the schedd's START_LOCAL_UNIVERSE: it must
// admit the server's task jobs and, on a CE, nothing else. It also checks
// that the expression admits IRI_TASK_EXECUTABLE, not another path.
func checkLocalUniverse(ctx context.Context, r *Report, e *Env) {
	const g = "schedd"
	cfg := e.Config
	expr, ok, err := e.Schedd.ConfigVal(ctx, "START_LOCAL_UNIVERSE")
	if err != nil {
		r.Warn(g, "local-universe", "the schedd must answer DC_CONFIG_VAL at READ", "could not ask the schedd for START_LOCAL_UNIVERSE: %v", err)
		return
	}
	if !ok || strings.TrimSpace(expr) == "" {
		expr = "TotalLocalJobsRunning < 200" // HTCondor's default
	}
	exe := cfg.Tasks.Executable
	task, err := taskAd(exe, cfg.ServiceUser)
	if err != nil {
		r.Warn(g, "local-universe", "", "could not build a task job ad: %v", err)
		return
	}
	admitsTask, err := evalStartLocal(expr, task)
	if err != nil {
		r.Fail(g, "local-universe", "fix START_LOCAL_UNIVERSE on the schedd's host", "%v", err)
		return
	}
	ceFix := "set START_LOCAL_UNIVERSE as docs/operating/ce.md shows, with IRI_TASK_EXECUTABLE's path in it"
	offCE := cfg.Backend == config.BackendCE && cfg.Topology == config.TopologyRemote
	if offCE {
		ceFix = "set START_LOCAL_UNIVERSE as docs/operating/offhost.md shows for a CE, with IRI_TASK_EXECUTABLE's path in it"
	}
	if !admitsTask {
		// Does it admit the server's tasks at another path?
		for _, p := range []string{"/usr/sbin/htcondor-iri", "/usr/bin/htcondor-iri", "/usr/local/sbin/htcondor-iri"} {
			if p == exe {
				continue
			}
			if alt, err := taskAd(p, cfg.ServiceUser); err == nil {
				if ok, _ := evalStartLocal(expr, alt); ok {
					r.Fail(g, "local-universe", fmt.Sprintf("set IRI_TASK_EXECUTABLE = %s, or put %s in START_LOCAL_UNIVERSE", p, exe),
						"START_LOCAL_UNIVERSE admits task jobs running %s, but IRI_TASK_EXECUTABLE is %s", p, exe)
					return
				}
			}
		}
		r.Fail(g, "local-universe", ceFix, "START_LOCAL_UNIVERSE does not admit the server's task jobs (%s fsop <op>): %s", exe, expr)
		return
	}
	if offCE {
		rc, err := routeCheckAd(exe, cfg.ServiceUser)
		if err != nil {
			r.Warn(g, "local-universe", "", "could not build a route-check job ad: %v", err)
			return
		}
		if ok, _ := evalStartLocal(expr, rc); !ok {
			r.Fail(g, "local-universe", ceFix,
				"START_LOCAL_UNIVERSE admits task jobs but not route-check jobs (%s ce-route match|route), so every submit fails: %s", exe, expr)
			return
		}
	}
	other, err := otherLocalAd("someuser")
	if err != nil {
		r.Warn(g, "local-universe", "", "could not build a job ad: %v", err)
		return
	}
	admitsOther, _ := evalStartLocal(expr, other)
	switch {
	case !admitsOther:
		what := "task jobs (" + exe + " fsop <op>)"
		if offCE {
			what = "task and route-check jobs (" + exe + " fsop <op>, ce-route match|route)"
		}
		r.Pass(g, "local-universe", "START_LOCAL_UNIVERSE admits %s and refuses other local-universe jobs", what)
	case cfg.Backend == config.BackendCE:
		r.Fail(g, "local-universe", ceFix,
			"START_LOCAL_UNIVERSE admits any local-universe job, not only the server's task jobs: %s", expr)
	default:
		r.Pass(g, "local-universe", "START_LOCAL_UNIVERSE admits task jobs (%s fsop <op>), and other local-universe jobs as an AP normally does", exe)
	}
}

func checkMirror(ctx context.Context, r *Report, e *Env) {
	const g = "htcondordb"
	cfg := e.Config
	if e.Mirror == nil {
		why := "no htcondordb is configured"
		if e.ConnErr != nil {
			why = "no connection: " + e.ConnErr.Error()
		}
		r.Fail(g, "reachable", "set COLLECTOR_HOST or IRI_HTCONDORDB_ADDRESS; htcondordb must run on the schedd's host in ScheddSync mode", "%s", why)
		return
	}
	tctx, cancel := e.timeout(ctx)
	defer cancel()
	info, err := e.Mirror.Discover(tctx)
	if err != nil {
		r.Fail(g, "reachable", "start htcondordb on the schedd's host (HTCONDORDB in DAEMON_LIST, HTCONDORDB_SYNC_SCHEDD = true)", "htcondordb is not found: %v", err)
		return
	}
	if err := e.Mirror.Open(tctx); err != nil {
		r.Fail(g, "reachable", fmt.Sprintf("htcondordb must accept %s@<domain> at READ", cfg.ServiceUser), "htcondordb %s refuses a session: %v", info.Address, err)
		return
	}
	r.Pass(g, "reachable", "htcondordb %s at %s answers", info.Name, info.Address)

	syncFix := "set HTCONDORDB_SYNC_SCHEDD = true on the schedd's host"
	switch {
	case !info.Syncing || !info.JobQueueReported:
		r.Fail(g, "mirror", syncFix, "htcondordb does not report mirroring a schedd's job queue")
		return
	case info.MirroredScheddName == "":
		r.Warn(g, "mirror", "upgrade htcondordb so it advertises the schedd it mirrors", "htcondordb does not say which schedd it mirrors")
	default:
		want := ""
		if e.Schedd != nil {
			if n, _, err := e.Schedd.Version(tctx); err == nil {
				want = n
			}
		}
		if want != "" && !strings.EqualFold(want, info.MirroredScheddName) {
			r.Fail(g, "mirror", "point IRI_HTCONDORDB_ADDRESS at the htcondordb on the schedd's own host",
				"htcondordb mirrors %s, not this deployment's schedd %s", info.MirroredScheddName, want)
			return
		}
		r.Pass(g, "mirror", "htcondordb mirrors %s", info.MirroredScheddName)
	}
	lag := time.Duration(info.JobQueueSecondsSync) * time.Second
	switch {
	case !info.JobQueueCaughtUp && info.JobQueueLagReported && info.JobQueueLagBytes > 0:
		r.Warn(g, "lag", "check htcondordb's log on the schedd's host", "htcondordb is %d bytes of the job queue log behind (last sync %s ago)", info.JobQueueLagBytes, lag)
	case lag > MirrorLagWarn:
		r.Warn(g, "lag", "check htcondordb's log on the schedd's host", "htcondordb last synced the job queue %s ago", lag)
	default:
		r.Pass(g, "lag", "job queue mirrored %s ago, caught up", lag)
	}
}

// checkTableOwners checks, through the schedd's configuration (htcondordb
// runs on its host and reads the same files), that every table the server
// writes is owned by the server's identity: otherwise any peer with WRITE
// at htcondordb can change incidents, events, the service mode and
// allocations.
func checkTableOwners(ctx context.Context, r *Report, e *Env) {
	const g = "htcondordb"
	cfg := e.Config
	lines := func(tables []string) string {
		var b strings.Builder
		for _, t := range tables {
			fmt.Fprintf(&b, "%s = %s@$(UID_DOMAIN)\n", store.OwnerKnob(t), cfg.ServiceUser)
		}
		return strings.TrimSpace(b.String())
	}
	fixFor := func(tables []string) string {
		return "on htcondordb's host (the schedd's), add to its configuration and run condor_reconfig:\n" + lines(tables)
	}
	if e.Schedd == nil {
		r.Warn(g, "table-owners", fixFor(store.OwnedTables), "the schedd cannot be asked for htcondordb's table owners")
		return
	}
	tctx, cancel := e.timeout(ctx)
	defer cancel()
	domain, _, err := e.Schedd.ConfigVal(tctx, "UID_DOMAIN")
	if err != nil {
		r.Warn(g, "table-owners", fixFor(store.OwnedTables), "could not ask the schedd for its configuration: %v", err)
		return
	}
	want := cfg.ServiceUser + "@" + strings.TrimSpace(domain)
	var missing, other []string
	for _, t := range store.OwnedTables {
		v, ok, err := e.Schedd.ConfigVal(tctx, store.OwnerKnob(t))
		if err != nil {
			r.Warn(g, "table-owners", fixFor(store.OwnedTables), "could not ask the schedd for %s: %v", store.OwnerKnob(t), err)
			return
		}
		switch v = strings.TrimSpace(v); {
		case !ok || v == "":
			missing = append(missing, t)
		case !strings.EqualFold(v, want):
			other = append(other, fmt.Sprintf("%s = %s", store.OwnerKnob(t), v))
		}
	}
	switch {
	case len(missing) > 0:
		r.Fail(g, "table-owners", fixFor(missing), "tables any peer with WRITE at htcondordb can change: %s", strings.Join(missing, ", "))
	case len(other) > 0:
		r.Fail(g, "table-owners", fmt.Sprintf("give them to %s, the server's identity (IRI_SERVICE_USER)", want),
			"tables owned by another identity, which the server cannot write: %s", strings.Join(other, "; "))
	default:
		r.Pass(g, "table-owners", "the %d iri_* tables are owned by %s", len(store.OwnedTables), want)
	}
}
