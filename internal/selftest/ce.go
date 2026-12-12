package selftest

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/PelicanPlatform/classad/classad"

	"github.com/bbockelm/htcondor-iri/internal/config"
)

// BlahConfig is BLAHP's configuration, which names the batch system's
// command directories.
const BlahConfig = "/etc/blah.config"

// slurmCommands are the Slurm commands BLAHP runs to submit, follow and
// cancel jobs.
var slurmCommands = []string{"sbatch", "squeue", "scontrol", "sacct", "scancel"}

// probeAd is a job the server would submit to a resource's queue.
func probeAd(queue, owner string) (*classad.ClassAd, error) {
	ad, err := submitAd("universe = vanilla\nexecutable = /bin/true\nqueue\n", owner)
	if err != nil {
		return nil, err
	}
	ad.InsertAttrString("queue", queue)
	ad.InsertAttrBool("IriJob", true)
	return ad, nil
}

// checkCE checks the CE's routes for each compute resource and the batch
// systems they lead to.
func checkCE(ctx context.Context, r *Report, e *Env) {
	const g = "ce"
	cfg := e.Config
	if e.Routes == nil {
		r.Skip(g, "routes", "no route checker")
		return
	}
	if len(cfg.Compute) == 0 {
		r.Fail(g, "routes", "list the CE's batch queues in IRI_COMPUTE_RESOURCES", "no compute resource is configured")
		return
	}
	tool := cfg.CE.RouterInfo
	type target struct{ kind, detail string }
	targets := map[target][]string{}
	for _, cr := range cfg.Compute {
		ad, err := probeAd(cr.Queue, cfg.ServiceUser)
		if err != nil {
			r.Fail(g, "route", "", "resource %s: building a job ad: %v", cr.Name, err)
			continue
		}
		tctx, cancel := e.timeout(ctx)
		m, err := e.Routes.Match(tctx, ad)
		cancel()
		if err != nil {
			fix := fmt.Sprintf("run `%s -match-jobs -diagnostic` by hand; IRI_CE_JOB_ROUTER_INFO names the tool", tool)
			if cfg.Topology == config.TopologyRemote {
				fix = "off-host the route check is a local-universe job on the CE: START_LOCAL_UNIVERSE must admit it (schedd/local-universe above)"
			}
			r.Fail(g, "router-tool", fix, "the route check does not work: %v", err)
			return
		}
		if m.Route == "" {
			routes := "none"
			if len(m.Routes) > 0 {
				routes = strings.Join(m.Routes, ", ")
			}
			r.Fail(g, "route", fmt.Sprintf("add a JobRouter route whose requirements accept queue %q, or change IRI_COMPUTE_%s_QUEUE", cr.Queue, cr.Name),
				"no route accepts a job for resource %s (queue %q); the CE's routes: %s", cr.Name, cr.Queue, routes)
			continue
		}
		tctx, cancel = e.timeout(ctx)
		routed, err := e.Routes.Route(tctx, ad)
		cancel()
		if err != nil || routed == nil {
			r.Warn(g, "route", fmt.Sprintf("run `%s -route-jobs` by hand", tool), "resource %s matches route %s, but routing it failed: %v", cr.Name, m.Route, err)
			continue
		}
		kind, detail := routeTarget(routed)
		r.Pass(g, "route", "resource %s (queue %q) → route %s → %s", cr.Name, cr.Queue, m.Route, describeTarget(kind, detail))
		t := target{kind, detail}
		targets[t] = append(targets[t], cr.Name)
	}
	keys := make([]target, 0, len(targets))
	for t := range targets {
		keys = append(keys, t)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i].kind+keys[i].detail < keys[j].kind+keys[j].detail })
	if cfg.Topology == config.TopologyRemote {
		if len(keys) > 0 {
			r.Skip(g, "batch-system", "off-host: the batch system's commands are on the CE's host; `self-test -e2e` runs a job through them")
		}
		return
	}
	for _, t := range keys {
		switch t.kind {
		case "slurm":
			checkSlurm(ctx, r, e)
		case "condor":
			checkCondorRoute(ctx, r, e, t.detail)
		default:
			r.Skip(g, "batch-system", "no check for %s (resources %s)", describeTarget(t.kind, t.detail), strings.Join(targets[t], ", "))
		}
	}
}

// routeTarget classifies a routed job: ("slurm", "") and the like for a
// BLAHP batch system, ("condor", "<schedd> <collector>") for an HTCondor
// route (empty detail for the router's own JOB_ROUTER_SCHEDD2).
func routeTarget(routed *classad.ClassAd) (kind, detail string) {
	gr, _ := routed.EvaluateAttrString("GridResource")
	f := strings.Fields(gr)
	switch {
	case len(f) >= 2 && strings.EqualFold(f[0], "batch"):
		return strings.ToLower(f[1]), strings.Join(f[2:], " ")
	case len(f) >= 1 && strings.EqualFold(f[0], "condor"):
		return "condor", strings.Join(f[1:], " ")
	case gr == "":
		if u, ok := routed.EvaluateAttrInt("JobUniverse"); ok && u != 9 {
			return "condor", ""
		}
	}
	return "unknown", gr
}

func describeTarget(kind, detail string) string {
	switch {
	case kind == "condor" && detail == "":
		return "the HTCondor pool (JOB_ROUTER_SCHEDD2)"
	case kind == "condor":
		return "the HTCondor pool " + detail
	case kind == "unknown":
		return fmt.Sprintf("GridResource %q", detail)
	}
	return "BLAHP " + kind
}

// slurmBinPath reads slurm_binpath from BLAHP's configuration.
func slurmBinPath(e *Env) string {
	b, err := e.ReadFile(BlahConfig)
	if err != nil {
		return ""
	}
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		k, v, ok := strings.Cut(strings.TrimSpace(sc.Text()), "=")
		if ok && strings.TrimSpace(k) == "slurm_binpath" {
			return strings.Trim(strings.TrimSpace(v), `"'`)
		}
	}
	return ""
}

// checkSlurm checks the Slurm commands BLAHP runs on this host, and that
// sacct returns accounting data.
func checkSlurm(ctx context.Context, r *Report, e *Env) {
	const g = "slurm"
	dir := slurmBinPath(e)
	where := "on PATH"
	if dir != "" {
		where = "in " + dir + " (slurm_binpath in " + BlahConfig + ")"
	}
	fix := "install the Slurm client commands on the CE host and point slurm_binpath in " + BlahConfig + " at them"
	paths := map[string]string{}
	missing := false
	for _, c := range slurmCommands {
		p := ""
		if dir != "" {
			cand := filepath.Join(dir, c)
			if fi, err := e.Stat(cand); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
				p = cand
			}
		} else if lp, err := e.LookPath(c); err == nil {
			p = lp
		}
		if p == "" {
			r.Fail(g, c, fix, "%s is not %s: BLAHP cannot run it", c, where)
			missing = true
			continue
		}
		paths[c] = p
		tctx, cancel := e.timeout(ctx)
		out, err := e.Run(tctx, p, "--version")
		cancel()
		if err != nil {
			r.Fail(g, c, "run `"+p+" --version` on the CE host to see why it fails", "%s --version fails: %v: %s", p, err, oneLine(out))
			missing = true
			continue
		}
		r.Pass(g, c, "%s: %s", p, oneLine(out))
	}
	sacct, ok := paths["sacct"]
	if !ok {
		if !missing {
			r.Fail(g, "accounting", fix, "sacct is missing")
		}
		return
	}
	tctx, cancel := e.timeout(ctx)
	out, err := e.Run(tctx, sacct, "--noheader", "--allocations", "--allusers", "--starttime", "now-1days", "--format", "JobID")
	cancel()
	text := string(out)
	switch {
	case strings.Contains(strings.ToLower(text), "accounting storage is disabled"):
		r.Fail(g, "accounting", "configure AccountingStorageType = accounting_storage/slurmdbd in slurm.conf and run slurmdbd",
			"sacct: Slurm accounting storage is disabled; job states after a job leaves squeue are lost")
	case err != nil:
		r.Fail(g, "accounting", "run sacct on the CE host to see why it fails; slurmdbd must be reachable", "sacct fails: %v: %s", err, oneLine(out))
	default:
		n := len(strings.Fields(text))
		r.Pass(g, "accounting", "sacct returns accounting data (%d job records in the last day)", n)
	}
}

// checkCondorRoute checks that the schedd an HTCondor route submits to is
// in its pool's collector.
func checkCondorRoute(ctx context.Context, r *Report, e *Env, detail string) {
	const g = "condor"
	cfg := e.Config
	schedd, pool := "", ""
	if f := strings.Fields(detail); len(f) >= 2 {
		schedd, pool = f[0], f[1]
	} else {
		schedd, _ = cfg.Param("JOB_ROUTER_SCHEDD2_NAME")
		pool, _ = cfg.Param("JOB_ROUTER_SCHEDD2_POOL")
	}
	if e.Collector == nil {
		r.Skip(g, "pool-schedd", "no collector client")
		return
	}
	if pool == "" || schedd == "" {
		r.Warn(g, "pool-schedd", "set JOB_ROUTER_SCHEDD2_NAME and JOB_ROUTER_SCHEDD2_POOL in the CE's configuration",
			"the route's target schedd is not named (JOB_ROUTER_SCHEDD2_NAME %q, JOB_ROUTER_SCHEDD2_POOL %q)", schedd, pool)
		return
	}
	tctx, cancel := e.timeout(ctx)
	defer cancel()
	if err := e.Collector(tctx, pool, schedd); err != nil {
		r.Fail(g, "pool-schedd", "start the pool's schedd, or fix JOB_ROUTER_SCHEDD2_NAME/JOB_ROUTER_SCHEDD2_POOL",
			"schedd %s is not in the collector %s: %v", schedd, pool, err)
		return
	}
	r.Pass(g, "pool-schedd", "schedd %s is in the collector %s", schedd, pool)
}

func oneLine(b []byte) string {
	s := strings.TrimSpace(string(b))
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i] + " ..."
	}
	if len(s) > 200 {
		s = s[:200] + "..."
	}
	return s
}
