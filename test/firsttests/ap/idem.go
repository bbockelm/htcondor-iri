package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"testing/fstest"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/webapi/idempotency"
)

// outcome of one guard.Begin.
type outcome struct {
	Step      string  `json:"step"`
	Want      string  `json:"want"`
	Got       string  `json:"got"`
	JobID     string  `json:"job_id,omitempty"`
	Where     string  `json:"where,omitempty"`
	Error     string  `json:"error,omitempty"`
	OK        bool    `json:"ok"`
	ElapsedMS float64 `json:"elapsed_ms"`
}

// begin runs Begin and classifies the answer. A successful claim is
// abandoned: these probes never submit.
func begin(ctx context.Context, g *idempotency.Guard, actor, key string) (string, *idempotency.DuplicateError, error) {
	claim, _, err := g.Begin(idempotency.WithKey(ctx, key), actor, taskSubmit)
	if err == nil {
		claim.Abandon()
		return "miss", nil, nil
	}
	var dup *idempotency.DuplicateError
	if errors.As(err, &dup) {
		return "duplicate", dup, err
	}
	var unv *idempotency.UnverifiableError
	if errors.As(err, &unv) {
		return "unverifiable", nil, err
	}
	return "error", nil, err
}

// cmdIdem is test (f): golang-htcondor's idempotency Guard with Lookups
// backed by the schedd (queue) and htcondordb (history), in FULL mode.
func cmdIdem(args []string) error {
	fs := flag.NewFlagSet("idem", flag.ExitOnError)
	timeout := fs.Duration("timeout", 180*time.Second, "deadline for each wait")
	_ = fs.Parse(args)

	ctx := context.Background()
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	domain := param(cfg, "UID_DOMAIN")
	svc, err := readToken("htcondor-iri")
	if err != nil {
		return err
	}
	atok, err := readToken("alice")
	if err != nil {
		return err
	}
	btok, err := readToken("bob")
	if err != nil {
		return err
	}
	actx, _, err := tokenContext(ctx, atok)
	if err != nil {
		return err
	}
	bctx, _, err := tokenContext(ctx, btok)
	if err != nil {
		return err
	}
	schedd, _, err := locateSchedd(actx, cfg)
	if err != nil {
		return err
	}
	loc := newLocator(cfg, svc)
	defer loc.Close()
	look := mirrorLookups{scheddQueue{schedd}, loc}
	gcfg := idempotency.Config{Mode: idempotency.ModeFull, HistoryWindow: 24 * time.Hour}
	alice, bob := "alice@"+domain, "bob@"+domain

	var steps []outcome
	record := func(step, want string, ctx context.Context, g *idempotency.Guard, actor, key string, wantWhere string) outcome {
		t := time.Now()
		got, dup, err := begin(ctx, g, actor, key)
		o := outcome{Step: step, Want: want, Got: got, Error: errString(err), ElapsedMS: ms(time.Since(t))}
		if dup != nil {
			o.JobID, o.Where = dup.JobID, dup.Where
		}
		o.OK = got == want && (wantWhere == "" || o.Where == wantWhere)
		steps = append(steps, o)
		return o
	}

	// 1. First submission with key K: held for spooling, so it stays in
	// the queue while the next steps probe it.
	key := "iri-f-" + nonce()
	g1 := idempotency.NewGuard(gcfg, look)
	claim, file, err := g1.Begin(idempotency.WithKey(actx, key), alice, taskSubmit)
	if err != nil {
		return fmt.Errorf("first Begin: %w", err)
	}
	cluster, procAds, err := schedd.SubmitRemote(actx, file)
	if err != nil {
		claim.Abandon()
		return err
	}
	claim.Commit(cluster)
	first := fmt.Sprintf("%d.0", cluster)

	// 2. Same server, same key: the in-process claim answers.
	record("same-guard-replay", "duplicate", actx, g1, alice, key, "was submitted by this server")
	// 3. A restarted server (fresh guard): the live queue answers.
	record("fresh-guard-queue", "duplicate", actx, idempotency.NewGuard(gcfg, look), alice, key, "is still in the queue")
	// 4. Keys are per account: bob's identical key is unused.
	record("other-user-same-key", "miss", bctx, idempotency.NewGuard(gcfg, look), bob, key, "")
	// 5. A fresh key is unused (the guard does not refuse everything).
	record("fresh-key", "miss", actx, idempotency.NewGuard(gcfg, look), alice, "iri-f-"+nonce(), "")

	// 6. Run the task to completion and fetch its result, so it leaves the
	// queue for history; wait until the mirror has it.
	if err := schedd.SpoolJobFilesFromFS(actx, procAds, fstest.MapFS{"request.json": {Data: []byte(`{"op":"firsttest"}`), Mode: 0o644}}); err != nil {
		return err
	}
	_ = schedd.RescheduleWithOptions(actx, &htcondor.RescheduleOptions{Force: true})
	if _, err := waitCompleted(actx, schedd, cluster, 100*time.Millisecond, *timeout); err != nil {
		return err
	}
	if _, _, err := fetchSandboxFile(actx, schedd, cluster, "result.json"); err != nil {
		return err
	}
	// The fetch does not end the job's stay in the queue (see the task
	// test's stage_out probe), so release it explicitly.
	if err := cleanupTask(actx, schedd, cluster, "edit"); err != nil {
		return err
	}
	goneAfter, err := waitGone(actx, schedd, cluster, 200*time.Millisecond, *timeout)
	if err != nil {
		return err
	}
	cons, _ := idempotency.Constraint(actx, alice, key)
	_, histLag, err := waitMirror(ctx, loc, tableHistory, cons, *timeout)
	if err != nil {
		return fmt.Errorf("job %s never reached htcondordb history: %w", first, err)
	}

	// 7. A restarted server after the job left the queue: history answers.
	record("fresh-guard-history", "duplicate", actx, idempotency.NewGuard(gcfg, look), alice, key, "has left the queue")

	ok := true
	for _, s := range steps {
		ok = ok && s.OK
		if s.Want == "duplicate" && s.JobID != first && s.JobID != fmt.Sprint(cluster) {
			ok = false
		}
	}
	emit(result{Test: "f", Status: verdict(ok), Summary: "idempotency Guard (FULL): claim, live queue and htcondordb history each name the first job",
		Details: map[string]any{"key": key, "first_job": first, "steps": steps,
			"left_queue_after_fetch_ms": ms(goneAfter), "history_row_wait_ms": ms(histLag),
			"history_constraint": cons}})
	return nil
}
