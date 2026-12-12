package main

import (
	"context"
	"flag"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/config"
	"github.com/htcondor/golang-htcondor/webapi/dbmirror"
	"github.com/htcondor/golang-htcondor/webapi/idempotency"
)

// Table names in htcondordb's ScheddSync mode.
const (
	tableJobs    = "jobs"
	tableHistory = "history"
)

var mirrorAttrs = []string{"ClusterId", "ProcId", "Owner", "JobStatus", "JobUniverse", "IriTask", "IriTaskOp", "IriJob",
	"IdempotencyKey", "ExitCode", "EnteredHistoryTime"}

// newLocator finds htcondordb through the collector, as htcondor-iri does
// when IRI_HTCONDORDB_ADDRESS is empty, and authenticates to it with the
// service account's IDTOKEN.
func newLocator(cfg *config.Config, serviceToken string) *dbmirror.Locator {
	return dbmirror.NewLocatorWithOptions(collectorFor(cfg), cfg, dbmirror.Options{
		TokenSource: func(context.Context) (string, error) { return serviceToken, nil },
	})
}

// mirrorQuery reads rows from one table. Both tables answer QueryRawProject
// in old ClassAd syntax (see golang-htcondor's httpserver idemLookups).
func mirrorQuery(ctx context.Context, loc *dbmirror.Locator, table, constraint string, attrs []string, limit int) ([]*classad.ClassAd, error) {
	dbc, release, _, err := loc.Client(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	rows, err := dbc.QueryRawProject(ctx, table, constraint, attrs, limit)
	if err != nil {
		return nil, err
	}
	ads := make([]*classad.ClassAd, 0, len(rows))
	for _, r := range rows {
		ad, err := classad.ParseOld(r)
		if err != nil {
			return nil, fmt.Errorf("parsing a %s row: %w", table, err)
		}
		ads = append(ads, ad)
	}
	return ads, nil
}

// waitMirror polls table until constraint matches a row, with a deadline.
func waitMirror(ctx context.Context, loc *dbmirror.Locator, table, constraint string, timeout time.Duration) (*classad.ClassAd, time.Duration, error) {
	start := time.Now()
	var lastErr error
	for time.Since(start) < timeout {
		ads, err := mirrorQuery(ctx, loc, table, constraint, mirrorAttrs, 1)
		if err == nil && len(ads) > 0 {
			return ads[0], time.Since(start), nil
		}
		lastErr = err
		time.Sleep(200 * time.Millisecond)
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no %s row matching %s", table, constraint)
	}
	return nil, time.Since(start), fmt.Errorf("after %s: %w", timeout, lastErr)
}

func adMap(ad *classad.ClassAd) map[string]any {
	if ad == nil {
		return nil
	}
	out := map[string]any{}
	for _, a := range mirrorAttrs {
		if e, ok := ad.Lookup(a); ok && e != nil {
			out[a] = e.String()
		}
	}
	return out
}

func adBool(ad *classad.ClassAd, attr string) bool {
	v, ok := ad.EvaluateAttrBool(attr)
	return ok && v
}

func adString(ad *classad.ClassAd, attr string) string {
	v, _ := ad.EvaluateAttrString(attr)
	return v
}

// cmdMirror is test (e).
//
//   - A task submitted with an idempotency key and left held (SubmitRemote,
//     no spool) must appear in the jobs table with IriTask and
//     IdempotencyKey on its proc row, which Go submits only carry through the
//     cluster ad.
//   - After it is removed, and for the -history clusters from (a) and (c),
//     the history table must hold the record with its custom attributes.
func cmdMirror(args []string) error {
	fs := flag.NewFlagSet("mirror", flag.ExitOnError)
	userName := fs.String("user", "alice", "user to submit the held task as")
	history := fs.String("history", "", "clusters that must be in history, as cluster:attr[=value],... ; attr must be true or equal value")
	timeout := fs.Duration("timeout", 120*time.Second, "per-row deadline")
	_ = fs.Parse(args)

	ctx := context.Background()
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	svc, err := readToken("htcondor-iri")
	if err != nil {
		return err
	}
	tok, err := readToken(*userName)
	if err != nil {
		return err
	}
	uctx, _, err := tokenContext(ctx, tok)
	if err != nil {
		return err
	}
	schedd, _, err := locateSchedd(uctx, cfg)
	if err != nil {
		return err
	}
	loc := newLocator(cfg, svc)
	defer loc.Close()

	ok := true
	details := map[string]any{}
	failures := []string{}

	// Live queue: a keyed, held task.
	key := "iri-e-" + nonce()
	g := idempotency.NewGuard(idempotency.Config{Mode: idempotency.ModeQueue}, queueOnly{schedd})
	claim, file, err := g.Begin(idempotency.WithKey(uctx, key), *userName+"@"+param(cfg, "UID_DOMAIN"), taskSubmit)
	if err != nil {
		return err
	}
	t0 := time.Now()
	cluster, _, err := schedd.SubmitRemote(uctx, file)
	if err != nil {
		claim.Abandon()
		return err
	}
	claim.Commit(cluster)
	row, lag, err := waitMirror(ctx, loc, tableJobs, fmt.Sprintf("ClusterId == %d && ProcId == 0", cluster), *timeout)
	details["queue_cluster"] = cluster
	details["queue_row"] = adMap(row)
	details["queue_row_lag_ms"] = ms(lag)
	if err != nil {
		ok = false
		failures = append(failures, "jobs: "+err.Error())
	} else if !adBool(row, "IriTask") || adString(row, "IdempotencyKey") != key || adString(row, "Owner") != *userName {
		ok = false
		failures = append(failures, fmt.Sprintf("jobs row lacks IriTask/IdempotencyKey/Owner: %v", adMap(row)))
	}
	// The key lookup the guard's history check makes, against the jobs
	// table, through the index-friendly clause.
	cons, _ := idempotency.Constraint(uctx, *userName+"@"+param(cfg, "UID_DOMAIN"), key)
	byKey, err := mirrorQuery(ctx, loc, tableJobs, cons, []string{"ClusterId", "ProcId"}, 5)
	details["queue_key_lookup_rows"] = len(byKey)
	if err != nil || len(byKey) == 0 {
		ok = false
		failures = append(failures, fmt.Sprintf("jobs key lookup %q: rows=%d err=%v", cons, len(byKey), err))
	}
	if _, err := schedd.RemoveJobsByID(uctx, []string{fmt.Sprintf("%d.0", cluster)}, "iri first test (e) cleanup"); err != nil {
		ok = false
		failures = append(failures, "remove: "+err.Error())
	}
	hrow, hlag, err := waitMirror(ctx, loc, tableHistory, fmt.Sprintf("ClusterId == %d && ProcId == 0", cluster), *timeout)
	details["removed_history_row"] = adMap(hrow)
	details["removed_history_lag_ms"] = ms(hlag)
	details["submit_to_history_row_ms"] = ms(time.Since(t0))
	if err != nil {
		ok = false
		failures = append(failures, "history (removed task): "+err.Error())
	} else if !adBool(hrow, "IriTask") || adString(hrow, "IdempotencyKey") != key {
		ok = false
		failures = append(failures, fmt.Sprintf("history row lacks IriTask/IdempotencyKey: %v", adMap(hrow)))
	}

	// History records for earlier tests' jobs.
	checked := []map[string]any{}
	for _, spec := range strings.Split(*history, ",") {
		if spec == "" {
			continue
		}
		parts := strings.SplitN(spec, ":", 2)
		c, err := strconv.Atoi(parts[0])
		if err != nil {
			return fmt.Errorf("bad -history entry %q", spec)
		}
		row, lag, err := waitMirror(ctx, loc, tableHistory, fmt.Sprintf("ClusterId == %d && ProcId == 0", c), *timeout)
		entry := map[string]any{"cluster": c, "row": adMap(row), "lag_ms": ms(lag)}
		if err != nil {
			ok = false
			failures = append(failures, fmt.Sprintf("history %d: %v", c, err))
		} else if len(parts) == 2 {
			for _, want := range strings.Split(parts[1], ";") {
				attr, val, hasVal := strings.Cut(want, "=")
				good := false
				if hasVal {
					good = adString(row, attr) == val
				} else {
					good = adBool(row, attr)
				}
				if !good {
					ok = false
					failures = append(failures, fmt.Sprintf("history %d: %s not as wanted (%v)", c, want, adMap(row)))
				}
			}
		}
		checked = append(checked, entry)
	}
	details["history_checked"] = checked
	details["failures"] = failures
	emit(result{Test: "e", Status: verdict(ok), Summary: "htcondordb (ScheddSync) mirrors the queue and history with IriTask/IriJob/IdempotencyKey", Details: details})
	return nil
}

// scheddQueue answers the guard's live-queue lookup from the schedd, as the
// caller in ctx. FetchIncludeClusterAd because the key lives on the cluster
// ad (golang-htcondor's httpserver does the same).
type scheddQueue struct{ s *htcondor.Schedd }

func (q scheddQueue) Queue(ctx context.Context, constraint string, attrs []string, limit int) ([]*classad.ClassAd, error) {
	ads, _, err := q.s.QueryWithOptions(ctx, constraint, &htcondor.QueryOptions{
		Limit: limit, Projection: attrs, FetchOpts: htcondor.FetchIncludeClusterAd})
	return ads, err
}

// queueOnly is a Lookups with no history (ModeQueue).
type queueOnly struct{ s *htcondor.Schedd }

func (q queueOnly) Queue(ctx context.Context, c string, a []string, l int) ([]*classad.ClassAd, error) {
	return scheddQueue(q).Queue(ctx, c, a, l)
}
func (queueOnly) History(context.Context, string, []string, int) ([]*classad.ClassAd, error) {
	return nil, idempotency.ErrHistoryUnavailable
}
func (queueOnly) HistoryConfigured() bool { return false }

// mirrorLookups is the guard's Lookups as htcondor-iri wires it: the live
// queue from the schedd, history from htcondordb over dbrpc.
type mirrorLookups struct {
	scheddQueue
	loc *dbmirror.Locator
}

func (m mirrorLookups) History(ctx context.Context, constraint string, attrs []string, limit int) ([]*classad.ClassAd, error) {
	ads, err := mirrorQuery(ctx, m.loc, tableHistory, constraint, attrs, limit)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", idempotency.ErrHistoryUnavailable, err)
	}
	return ads, nil
}

func (m mirrorLookups) HistoryConfigured() bool { return m.loc != nil }
