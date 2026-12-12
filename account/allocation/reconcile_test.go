package allocation

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
)

// hist is a finished job: wall seconds on cpus, entered history at eht.
func hist(t *testing.T, id int, owner, project string, wall, cpus int, eht time.Time) *classad.ClassAd {
	return mustAd(t, fmt.Sprintf(`[GlobalJobId = "ap#%d.0#1"; ClusterId = %d; ProcId = 0; QDate = 1; Owner = %q; ProjectName = %q;
		RemoteWallClockTime = %d; RequestCpus = %d; EnteredHistoryTime = %d; JobStatus = 4]`, id, id, owner, project, wall, cpus, eht.Unix()))
}

// running is a job in the queue that started at start, after prior
// seconds of earlier runs.
func running(t *testing.T, id int, owner, project string, prior, cpus int, start time.Time) *classad.ClassAd {
	return mustAd(t, fmt.Sprintf(`[GlobalJobId = "ap#%d.0#1"; ClusterId = %d; ProcId = 0; QDate = 1; Owner = %q; ProjectName = %q;
		RemoteWallClockTime = %d; RequestCpus = %d; JobStatus = 2; JobCurrentStartDate = %d]`, id, id, owner, project, prior, cpus, start.Unix()))
}

func TestReconcileIdempotent(t *testing.T) {
	e := newEnv(t)
	e.mirror.add(TableHistory,
		hist(t, 1, "alice", "ProjA", 7200, 4, t0.Add(-3*time.Hour)),
		hist(t, 2, "alice", "ProjA", 3600, 1, t0.Add(-2*time.Hour)),
		hist(t, 3, "bob", "ProjB", 10800, 2, t0.Add(-time.Hour)),
		// Never charged: a task job, and a job with no project.
		mustAd(t, `[GlobalJobId = "ap#4.0#1"; ClusterId = 4; Owner = "alice"; ProjectName = "ProjA"; IriTask = true; RemoteWallClockTime = 99999; EnteredHistoryTime = 1796000000]`),
		mustAd(t, `[GlobalJobId = "ap#5.0#1"; ClusterId = 5; Owner = "alice"; RemoteWallClockTime = 99999; EnteredHistoryTime = 1796000000]`),
	)
	e.mirror.add(TableJobs, running(t, 6, "alice", "ProjA", 0, 1, t0.Add(-30*time.Minute)))
	r := e.reconciler(ReconcilerOptions{Rule: Rule{CoresPerNode: 2}})

	res := e.pass(r)
	if res.Charged != 3 || res.Queue != 1 || res.HistoryRead != 3 {
		t.Fatalf("first pass: %+v; want 3 charged, 1 in the queue, 3 read", res)
	}
	// ProjA: 2 h x 4 cpus / 2 = 4, 1 h x 1 / 2 = 0.5, running 0.5 h x 1 / 2 = 0.25.
	if u := e.usage("ProjA", ""); !near(u.NodeHours, 4.75) || u.Jobs != 2 || u.RunningJobs != 1 || !near(u.RunningNodeHours, 0.25) {
		t.Errorf("ProjA usage %+v; want 4.75 node-hours, 2 jobs, 1 running (0.25)", u)
	}
	// Project names compare without case.
	if u := e.usage("projb", ""); !near(u.NodeHours, 3) || u.Jobs != 1 {
		t.Errorf("ProjB usage %+v; want 3 node-hours, 1 job", u)
	}

	for i := range 3 {
		res = e.pass(r)
		if res.Charged != 0 {
			t.Errorf("pass %d charged %d again", i+2, res.Charged)
		}
	}
	if n := e.ledgerJobs(); n != 3 {
		t.Errorf("ledger has %d jobs; want 3", n)
	}
	if u := e.usage("ProjA", ""); !near(u.NodeHours, 4.75) {
		t.Errorf("ProjA usage after repeated passes %+v; want 4.75", u)
	}
	cp, err := e.store.Checkpoint(context.Background())
	if err != nil || cp.Charged != 3 || cp.Watermark != t0.Add(-time.Hour).Unix()+1 {
		t.Errorf("checkpoint %+v (%v); want 3 charged, watermark just past the newest record", cp, err)
	}
}

func TestReconcileRestartMidPass(t *testing.T) {
	e := newEnv(t)
	for i := 1; i <= 7; i++ {
		e.mirror.add(TableHistory, hist(t, i, "alice", "ProjA", 3600, 1, t0.Add(time.Duration(i-10)*time.Hour)))
	}
	// Pages of 2: the third ledger write fails, after two pages were
	// stored with their checkpoint. A page after the first rereads the
	// record at the previous page's last second, so two pages hold 3 jobs.
	e.db.failAt = 3
	r := e.reconciler(ReconcilerOptions{PageSize: 2})
	if _, err := r.Pass(context.Background()); !errors.Is(err, errInjected) {
		t.Fatalf("pass: %v; want the injected failure", err)
	}
	if n := e.ledgerJobs(); n != 3 {
		t.Fatalf("after the failed pass the ledger has %d jobs; want 3", n)
	}
	// A new reconciler (a restarted server) finishes the job.
	e.db.failAt = 0
	res := e.pass(e.reconciler(ReconcilerOptions{PageSize: 2}))
	if res.Charged != 4 {
		t.Errorf("resumed pass charged %d; want the remaining 4", res.Charged)
	}
	if n := e.ledgerJobs(); n != 7 {
		t.Errorf("ledger has %d jobs; want 7", n)
	}
	if u := e.usage("ProjA", ""); !near(u.NodeHours, 7) || u.Jobs != 7 {
		t.Errorf("usage %+v; want 7 node-hours over 7 jobs", u)
	}

	// A failure between the ledger and the running table leaves both
	// consistent at the next pass.
	e.mirror.add(TableJobs, running(t, 20, "bob", "ProjA", 0, 1, t0.Add(-time.Hour)))
	e.db.failAt = e.db.writes + 2 // the ledger write succeeds, the running write fails
	if _, err := r.Pass(context.Background()); !errors.Is(err, errInjected) {
		t.Fatalf("pass: %v; want the injected failure", err)
	}
	e.db.failAt = 0
	e.pass(r)
	if u := e.usage("ProjA", ""); !near(u.NodeHours, 8) || u.RunningJobs != 1 {
		t.Errorf("usage %+v; want 8 node-hours with 1 running", u)
	}
}

func TestReconcileRunningAccrual(t *testing.T) {
	e := newEnv(t)
	// 30 min of earlier runs, running for 1 h now, 4 cores, 2 per node.
	e.mirror.add(TableJobs,
		running(t, 1, "alice", "ProjA", 1800, 4, t0.Add(-time.Hour)),
		// Idle after an eviction: its earlier run counts.
		mustAd(t, `[GlobalJobId = "ap#2.0#1"; ClusterId = 2; Owner = "bob"; ProjectName = "ProjA"; RemoteWallClockTime = 3600; RequestCpus = 2; JobStatus = 1]`),
		// Idle and never run: nothing to count, and no row.
		mustAd(t, `[GlobalJobId = "ap#3.0#1"; ClusterId = 3; Owner = "bob"; ProjectName = "ProjA"; RemoteWallClockTime = 0; RequestCpus = 2; JobStatus = 1]`),
	)
	r := e.reconciler(ReconcilerOptions{Rule: Rule{CoresPerNode: 2}})
	res := e.pass(r)
	if res.Queue != 2 {
		t.Fatalf("queue %d; want 2 jobs with usage", res.Queue)
	}
	// alice: 1.5 h x 4 / 2 = 3; bob: 1 h x 2 / 2 = 1.
	if u := e.usage("ProjA", ""); !near(u.NodeHours, 4) || u.RunningJobs != 2 || u.Jobs != 0 {
		t.Errorf("usage %+v; want 4 node-hours, 2 in the queue, 0 finished", u)
	}
	if u := e.usage("ProjA", "alice"); !near(u.NodeHours, 3) {
		t.Errorf("alice's usage %+v; want 3", u)
	}
	e.clock.Add(time.Hour)
	e.pass(r)
	if u := e.usage("ProjA", "alice"); !near(u.NodeHours, 5) {
		t.Errorf("alice's usage an hour later %+v; want 5", u)
	}
	acc, err := e.store.Accruals(context.Background(), "ProjA")
	if err != nil || len(acc) != 2 {
		t.Errorf("running rows %+v (%v); want 2", acc, err)
	}
}

func TestReconcileJobFinishesBetweenPasses(t *testing.T) {
	e := newEnv(t)
	e.mirror.add(TableJobs, running(t, 1, "alice", "ProjA", 0, 1, t0.Add(-time.Hour)))
	r := e.reconciler(ReconcilerOptions{})
	e.pass(r)
	if u := e.usage("ProjA", ""); !near(u.NodeHours, 1) || u.RunningJobs != 1 {
		t.Fatalf("usage %+v; want 1 node-hour running", u)
	}
	// It finishes 30 min later after 1.5 h, and is in both the queue and
	// the history for a moment (the mirror reads them separately).
	e.clock.Add(30 * time.Minute)
	e.mirror.add(TableHistory, hist(t, 1, "alice", "ProjA", 5400, 1, e.clock.Now()))
	res := e.pass(r)
	if res.Charged != 1 || res.Queue != 0 {
		t.Errorf("pass %+v; want 1 charged and nothing left in the queue table", res)
	}
	if u := e.usage("ProjA", ""); !near(u.NodeHours, 1.5) || u.Jobs != 1 || u.RunningJobs != 0 {
		t.Errorf("usage %+v; want 1.5 node-hours, charged once", u)
	}
	e.mirror.remove(TableJobs, "ap#1.0#1")
	e.clock.Add(time.Minute)
	if res := e.pass(r); res.Charged != 0 {
		t.Errorf("charged %d again after it left the queue", res.Charged)
	}
	if u := e.usage("ProjA", ""); !near(u.NodeHours, 1.5) {
		t.Errorf("usage %+v; want 1.5", u)
	}
}

// A job that stayed in the queue after it finished reaches the history
// with an EnteredHistoryTime older than the checkpoint; it is found by
// its GlobalJobId.
func TestReconcileLateHistoryRecord(t *testing.T) {
	e := newEnv(t)
	done := t0.Add(-48 * time.Hour)
	e.mirror.add(TableJobs, mustAd(t, fmt.Sprintf(`[GlobalJobId = "ap#1.0#1"; ClusterId = 1; Owner = "alice"; ProjectName = "ProjA"; RemoteWallClockTime = 7200; RequestCpus = 1; JobStatus = 4; CompletionDate = %d]`, done.Unix())))
	e.mirror.add(TableHistory, hist(t, 2, "bob", "ProjA", 3600, 1, t0.Add(-time.Minute)))
	r := e.reconciler(ReconcilerOptions{})
	e.pass(r)
	if u := e.usage("ProjA", ""); !near(u.NodeHours, 3) || u.RunningJobs != 1 {
		t.Fatalf("usage %+v; want 3 (1 finished, 2 still in the queue)", u)
	}
	// It leaves the queue; the history has it next pass, two days back.
	e.mirror.remove(TableJobs, "ap#1.0#1")
	e.clock.Add(time.Hour)
	res := e.pass(r)
	if res.Departed != 1 || res.Charged != 0 {
		t.Errorf("pass %+v; want 1 departed, nothing charged yet", res)
	}
	if u := e.usage("ProjA", ""); !near(u.NodeHours, 3) {
		t.Errorf("usage while departed %+v; want 3", u)
	}
	e.mirror.add(TableHistory, hist(t, 1, "alice", "ProjA", 7200, 1, done))
	e.clock.Add(time.Hour)
	res = e.pass(r)
	if res.Charged != 1 || res.Departed != 0 {
		t.Errorf("pass %+v; want the late record charged", res)
	}
	if u := e.usage("ProjA", ""); !near(u.NodeHours, 3) || u.Jobs != 2 || u.RunningJobs != 0 {
		t.Errorf("usage %+v; want 3 node-hours over 2 finished jobs", u)
	}
}

func TestReconcileDepartedNeverInHistory(t *testing.T) {
	e := newEnv(t)
	e.mirror.add(TableJobs, running(t, 1, "alice", "ProjA", 0, 1, t0.Add(-2*time.Hour)))
	r := e.reconciler(ReconcilerOptions{DepartedTTL: 24 * time.Hour})
	e.pass(r)
	e.mirror.remove(TableJobs, "ap#1.0#1")
	e.pass(r)
	e.clock.Add(25 * time.Hour)
	res := e.pass(r)
	if res.FromSnapshot != 1 || res.Charged != 1 {
		t.Errorf("pass %+v; want the job charged from its snapshot", res)
	}
	if u := e.usage("ProjA", ""); !near(u.NodeHours, 2) || u.Jobs != 1 || u.RunningJobs != 0 {
		t.Errorf("usage %+v; want 2 node-hours from the snapshot", u)
	}
}

func TestReconcileOneSecondLargerThanAPage(t *testing.T) {
	e := newEnv(t)
	for i := 1; i <= 5; i++ {
		e.mirror.add(TableHistory, hist(t, i, "alice", "ProjA", 3600, 1, t0.Add(-time.Hour)))
	}
	e.mirror.add(TableHistory, hist(t, 6, "alice", "ProjA", 3600, 1, t0))
	res := e.pass(e.reconciler(ReconcilerOptions{PageSize: 2}))
	if res.Charged != 6 {
		t.Errorf("charged %d; want 6", res.Charged)
	}
	if n := e.ledgerJobs(); n != 6 {
		t.Errorf("ledger has %d jobs; want 6", n)
	}
}

func TestReconcilePacing(t *testing.T) {
	e := newEnv(t)
	for i := 1; i <= 10; i++ {
		e.mirror.add(TableHistory, hist(t, i, "alice", "ProjA", 3600, 1, t0.Add(time.Duration(i-20)*time.Hour)))
	}
	r := e.reconciler(ReconcilerOptions{PageSize: 2, MaxPages: 2})
	var charged, passes int
	for passes = 1; passes <= 20; passes++ {
		res := e.pass(r)
		charged += res.Charged
		if res.HistoryRead > 4 {
			t.Errorf("pass %d read %d records; want at most 2 pages of 2", passes, res.HistoryRead)
		}
		if !res.Behind {
			break
		}
	}
	if charged != 10 || passes < 3 || passes > 20 {
		t.Errorf("charged %d over %d passes; want 10 over several passes", charged, passes)
	}
}
