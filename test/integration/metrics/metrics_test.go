//go:build linux || darwin

// Package metrics_test checks the server's metrics and dashboards end to
// end against a personal HTCondor (internal/condortest): a job alice
// submits through the API shows on /metrics, in her dashboard and not in
// bob's, and in the counters the server keeps in htcondordb.
//
//	PATH=<htcondor>/sbin:<htcondor>/bin:$PATH go test -v ./test/integration/metrics
package metrics_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bbockelm/htcondor-iri/internal/condortest"
)

func TestMain(m *testing.M) {
	// Writes and history reads every 10 seconds instead of every minute.
	os.Exit(condortest.Run(m, condortest.Options{Config: "IRI_METRICS_PERSIST_INTERVAL = 10\n"}))
}

const deadline = 4 * time.Minute

// scrape reads /metrics on the API's listener with tok.
func scrape(ctx context.Context, env *condortest.Env, tok string) (int, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, env.URL+"/metrics", nil)
	if err != nil {
		return 0, "", err
	}
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), err
}

// value is the sample of the series with exactly these labels, sorted by
// name as Prometheus writes them; -1 when absent.
func value(text, series string) float64 {
	re := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(series) + ` (\S+)$`)
	m := re.FindStringSubmatch(text)
	if m == nil {
		return -1
	}
	v, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return -1
	}
	return v
}

type dashboard struct {
	User   string `json:"user"`
	Recent []struct {
		Window        string  `json:"window"`
		JobsCompleted int     `json:"jobs_completed"`
		CoreHours     float64 `json:"core_hours"`
	} `json:"recent"`
}

func TestJobShowsOnMetricsAndDashboard(t *testing.T) {
	env := condortest.Get(t)
	checks := condortest.NewChecks(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*deadline)
	defer cancel()
	alice, bob := env.Users[0], env.Users[1] // alice is the demo's administrator
	aliceTok := env.Token(t, alice)

	// /metrics on the API's listener: an administrator's token, not
	// another account's, not none.
	code, _, err := scrape(ctx, env, "")
	checks.Check("no token", err == nil && code == http.StatusUnauthorized, "%d %v", code, err)
	code, _, err = scrape(ctx, env, env.Token(t, bob))
	checks.Check("non-administrator", err == nil && code == http.StatusForbidden, "%d %v", code, err)

	dir := env.Home(alice)
	spec := map[string]any{
		"name": "metrics-job", "executable": "/bin/sh", "arguments": []string{"-c", "sleep 1"},
		"directory": dir, "stdout_path": "metrics-job.out", "stderr_path": "metrics-job.err",
		"resources": map[string]any{"node_count": 1, "process_count": 1, "memory": 64 << 20},
	}
	c := env.Client(alice)
	r, err := c.Do(ctx, http.MethodPost, "/compute/job/"+env.ComputeID, spec, nil)
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	if r.Status != http.StatusOK {
		t.Fatalf("submit: %d %s", r.Status, r.Body)
	}
	id := condortest.Str(r.JSON(), "id")
	job, err := c.WaitJob(ctx, env.ComputeID, id, deadline)
	if err != nil {
		t.Fatalf("job %s: %v", id, err)
	}
	checks.Check("job completed", condortest.Str(job, "status", "state") == "completed", "%v", job["status"])

	submitted := fmt.Sprintf(`iri_jobs_total{action="submit",outcome="ok",resource=%q}`, env.ComputeID)
	finished := fmt.Sprintf(`iri_jobs_finished_total{outcome="completed",resource=%q}`, env.ComputeID)
	launch := `iri_http_requests_total{code="200",operation="launchJob"}`
	var text string
	err = condortest.Poll(ctx, deadline, time.Second, func(ctx context.Context) (bool, error) {
		code, text, err = scrape(ctx, env, aliceTok)
		return err == nil && code == http.StatusOK && value(text, finished) >= 1, err
	})
	checks.Check("finished job counted", err == nil, "%v; %s = %v", err, finished, value(text, finished))
	checks.Check("submit counted", value(text, submitted) == 1, "%s = %v", submitted, value(text, submitted))
	checks.Check("request counted", value(text, launch) == 1, "%s = %v", launch, value(text, launch))
	checks.Check("token accepted", strings.Contains(text, `iri_auth_total{outcome="accepted",provider="demo",reason="ok"}`), "accepted demo tokens: %v", strings.Contains(text, `provider="demo"`))
	checks.Check("schedd probed", value(text, `iri_backend_up{backend="schedd"}`) == 1, "schedd probe %v", value(text, `iri_backend_up{backend="schedd"}`))

	// Alice's dashboard has the job; bob's does not.
	web := env.WebLogin(t, alice)
	var d dashboard
	err = condortest.Poll(ctx, deadline, time.Second, func(ctx context.Context) (bool, error) {
		r, err := web.Get(ctx, "/web/api/dashboard")
		if err != nil || r.Status != http.StatusOK {
			return false, err
		}
		d = dashboard{}
		if err := r.Decode(&d); err != nil {
			return false, err
		}
		return len(d.Recent) == 2 && d.Recent[0].JobsCompleted >= 1, nil
	})
	checks.Check("alice's dashboard", err == nil && d.User == alice, "%v %+v", err, d)
	bobWeb := env.WebLogin(t, bob)
	br, err := bobWeb.Get(ctx, "/web/api/dashboard")
	var bd dashboard
	if err == nil {
		err = br.Decode(&bd)
	}
	checks.Check("bob's dashboard", err == nil && bd.User == bob && len(bd.Recent) == 2 && bd.Recent[1].JobsCompleted == 0, "%v %+v", err, bd)
	ar, err := bobWeb.Get(ctx, "/web/api/admin/dashboard")
	adminStatus := 0
	if ar != nil {
		adminStatus = ar.Status
	}
	checks.Check("admin dashboard refused to bob", err == nil && adminStatus == http.StatusForbidden, "%d %v", adminStatus, err)

	// The counters are in htcondordb, under this server's instance.
	err = condortest.Poll(ctx, deadline, time.Second, func(ctx context.Context) (bool, error) {
		ads, err := env.MirrorAds(ctx, "iri_metrics", `Kind == "totals"`, "Counters")
		if err != nil {
			return false, nil
		}
		for _, ad := range ads {
			if s, _ := ad.EvaluateAttrString("Counters"); strings.Contains(s, "iri_jobs_finished_total") {
				return true, nil
			}
		}
		return false, nil
	})
	checks.Check("counters stored", err == nil, "%v", err)
	checks.Done(12)
}
