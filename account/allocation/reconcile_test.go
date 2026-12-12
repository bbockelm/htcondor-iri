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

// idleJob is an idle job declaring duration seconds (0: none) on cpus.
func idleJob(t *testing.T, id int, owner, project string, duration, cpus int, qdate time.Time) *classad.ClassAd {
	return mustAd(t, fmt.Sprintf(`[GlobalJobId = "ap#%d.0#1"; ClusterId = %d; ProcId = 0; QDate = %d; Owner = %q; ProjectName = %q;
		RemoteWallClockTime = 0; RequestCpus = %d; JobStatus = 1; AllowedExecuteDuration = %d; IriJob = true]`, id, id, qdate.Unix(), owner, project, cpus, duration))
}

// plainIdleJob is idleJob submitted with condor_submit: no IriJob.
func plainIdleJob(t *testing.T, id int, owner, project string, duration, cpus int, qdate time.Time) *classad.ClassAd {
	ad := idleJob(t, id, owner, project, duration, cpus, qdate)
	ad.Delete("IriJob")
	return ad
}

func TestReconcileIdempotent(t *testing.T) {
	e := newEnv(t)
	e.finish(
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
	if res.Charged != 3 || res.Queue != 1 || res.HistoryRead != 5 || res.Fallback {
		t.Fatalf("first pass: %+v; want 3 charged, 1 in the queue, 5 read from the log", res)
	}
	// ProjA: 2 h x 4 cpus / 2 = 4, 1 h x 1 / 2 = 0.5, running 0.5 h x 1 / 2 = 0.25.
	if u := e.usage("ProjA", ""); !near(u.NodeHours, 4.75) || u.Jobs != 2 || u.RunningJobs != 1 || !near(u.RunningNodeHours, 0.25) {
		t.Errorf("ProjA usage %+v; want 4.75 node-hours, 2 jobs, 1 running (0.25)", u)
	}
	if u := e.usage("projb", ""); !near(u.NodeHours, 3) || u.Jobs != 1 {
		t.Errorf("ProjB usage %+v; want 3 node-hours, 1 job", u)
	}
	for i := range 3 {
		if res = e.pass(r); res.Charged != 0 || res.HistoryRead != 0 {
			t.Errorf("pass %d: %+v; want nothing read or charged", i+2, res)
		}
	}
	if n := e.ledgerJobs(); n != 3 {
		t.Errorf("ledger has %d jobs; want 3", n)
	}
	cp, err := e.store.Checkpoint(context.Background())
	if err != nil || cp.Charged != 3 || string(cp.Cursor) != "0:5" || cp.LastKey != "job:ap#5.0#1" {
		t.Errorf("checkpoint %+v (%v); want 3 charged, the log position after record 5", cp, err)
	}
}

func TestReconcileRestartMidPass(t *testing.T) {
	e := newEnv(t)
	for i := 1; i <= 7; i++ {
		e.finish(hist(t, i, "alice", "ProjA", 3600, 1, t0.Add(time.Duration(i-10)*time.Hour)))
	}
	// Pages of 2: the third ledger write fails, after two pages were
	// stored with the checkpoint.
	e.db.failAt = 3
	r := e.reconciler(ReconcilerOptions{PageSize: 2})
	if _, err := r.Pass(context.Background()); !errors.Is(err, errInjected) {
		t.Fatalf("pass: %v; want the injected failure", err)
	}
	if n := e.ledgerJobs(); n != 4 {
		t.Fatalf("after the failed pass the ledger has %d jobs; want 4", n)
	}
	// A new reconciler (a restarted server) reads on from the checkpoint.
	e.db.failAt = 0
	res := e.pass(e.reconciler(ReconcilerOptions{PageSize: 2}))
	if res.Charged != 3 || res.HistoryRead != 3 {
		t.Errorf("resumed pass %+v; want the remaining 3 read and charged", res)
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
	e.mirror.add(TableJobs,
		running(t, 1, "alice", "ProjA", 1800, 4, t0.Add(-time.Hour)),
		mustAd(t, `[GlobalJobId = "ap#2.0#1"; ClusterId = 2; Owner = "bob"; ProjectName = "ProjA"; RemoteWallClockTime = 3600; RequestCpus = 2; JobStatus = 1]`),
		mustAd(t, `[GlobalJobId = "ap#3.0#1"; ClusterId = 3; Owner = "bob"; ProjectName = "ProjA"; RemoteWallClockTime = 0; RequestCpus = 2; JobStatus = 1]`),
	)
	r := e.reconciler(ReconcilerOptions{Rule: Rule{CoresPerNode: 2}})
	if res := e.pass(r); res.Queue != 2 {
		t.Fatalf("queue %d; want 2 jobs with usage", res.Queue)
	}
	if u := e.usage("ProjA", ""); !near(u.NodeHours, 4) || u.RunningJobs != 2 || u.Jobs != 0 || u.Reserved != 0 {
		t.Errorf("usage %+v; want 4 node-hours, 2 in the queue, nothing reserved", u)
	}
	e.clock.Add(time.Hour)
	e.pass(r)
	if u := e.usage("ProjA", "alice"); !near(u.NodeHours, 5) {
		t.Errorf("alice's usage an hour later %+v; want 5", u)
	}
}

func TestReconcileReservations(t *testing.T) {
	e := newEnv(t)
	e.mirror.add(TableJobs,
		// 2 h on 4 cores at 2 per node: 4 node-hours reserved.
		idleJob(t, 1, "alice", "ProjA", 7200, 4, t0),
		// No duration: nothing reserved.
		idleJob(t, 2, "alice", "ProjA", 0, 4, t0),
		// Held by its user: still reserves (1 h, 2 cores: 1).
		mustAd(t, `[GlobalJobId = "ap#3.0#1"; ClusterId = 3; Owner = "bob"; ProjectName = "ProjA"; JobStatus = 5; HoldReason = "via condor_hold"; AllowedExecuteDuration = 3600; RequestCpus = 2; IriJob = true]`),
		// Held by the enforcer: reserves nothing while held.
		mustAd(t, `[GlobalJobId = "ap#4.0#1"; ClusterId = 4; Owner = "bob"; ProjectName = "ProjA"; JobStatus = 5; HoldReason = "`+HoldReason("ProjA")+` (by user bob)"; AllowedExecuteDuration = 36000; RequestCpus = 2; IriJob = true]`),
		// Submitted with condor_submit: a duration reserves nothing, idle
		// or held, and a task job reserves nothing either.
		plainIdleJob(t, 6, "carol", "ProjA", 36000, 8, t0),
		mustAd(t, `[GlobalJobId = "ap#7.0#1"; ClusterId = 7; Owner = "carol"; ProjectName = "ProjA"; JobStatus = 5; HoldReason = "mine"; AllowedExecuteDuration = 36000; RequestCpus = 8]`),
		mustAd(t, `[GlobalJobId = "ap#8.0#1"; ClusterId = 8; Owner = "carol"; ProjectName = "ProjA"; JobStatus = 1; AllowedExecuteDuration = 36000; RequestCpus = 8; IriJob = true; IriTask = true]`),
		// A condor_submit job that ran 10 min and is idle again: its
		// usage counts (10 min x 6 cores / 2 = 0.5), its duration does not.
		mustAd(t, `[GlobalJobId = "ap#9.0#1"; ClusterId = 9; Owner = "carol"; ProjectName = "ProjA"; JobStatus = 1; RemoteWallClockTime = 600; AllowedExecuteDuration = 36000; RequestCpus = 6]`),
		// Running: its time so far counts as usage, not reservation.
		mustAd(t, fmt.Sprintf(`[GlobalJobId = "ap#5.0#1"; ClusterId = 5; Owner = "bob"; ProjectName = "ProjA"; JobStatus = 2; JobCurrentStartDate = %d; AllowedExecuteDuration = 36000; RequestCpus = 2; RemoteWallClockTime = 0]`, t0.Add(-time.Hour).Unix())),
	)
	r := e.reconciler(ReconcilerOptions{Rule: Rule{CoresPerNode: 2}})
	if res := e.pass(r); res.Queue != 4 {
		t.Errorf("queue %d; want 4 rows (two reserving, one running, one evicted)", res.Queue)
	}
	u := e.usage("ProjA", "")
	if !near(u.Reserved, 5) || u.ReservedJobs != 2 || !near(u.NodeHours, 1.5) || !near(u.Committed(), 6.5) {
		t.Errorf("usage %+v; want 5 reserved by 2 API jobs, 1.5 used", u)
	}
	// Job 1 starts: its reservation becomes usage.
	e.mirror.remove(TableJobs, "ap#1.0#1")
	e.mirror.add(TableJobs, running(t, 1, "alice", "ProjA", 0, 4, t0))
	e.clock.Add(30 * time.Minute)
	e.pass(r)
	if u := e.usage("ProjA", ""); !near(u.Reserved, 1) || !near(u.NodeHours, 1.5+1+0.5) {
		t.Errorf("after the start %+v; want 1 reserved, 3 used", u)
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
	// It finishes 30 min later after 1.5 h, and is in both the queue
	// (completed) and the history for a moment.
	e.clock.Add(30 * time.Minute)
	e.mirror.remove(TableJobs, "ap#1.0#1")
	e.mirror.add(TableJobs, mustAd(t, `[GlobalJobId = "ap#1.0#1"; ClusterId = 1; Owner = "alice"; ProjectName = "ProjA"; RemoteWallClockTime = 5400; JobStatus = 4]`))
	e.finish(hist(t, 1, "alice", "ProjA", 5400, 1, e.clock.Now()))
	if res := e.pass(r); res.Charged != 1 || res.Queue != 0 {
		t.Errorf("pass %+v; want 1 charged and nothing left in the queue table", res)
	}
	if u := e.usage("ProjA", ""); !near(u.NodeHours, 1.5) || u.Jobs != 1 || u.RunningJobs != 0 {
		t.Errorf("usage %+v; want 1.5 node-hours, charged once", u)
	}
	// Next pass it is still in the queue table (the mirror lags), and
	// the ledger already has it: not counted twice.
	e.clock.Add(time.Minute)
	if res := e.pass(r); res.Charged != 0 || res.Queue != 0 {
		t.Errorf("pass %+v; want nothing charged and no queue row", res)
	}
	if u := e.usage("ProjA", ""); !near(u.NodeHours, 1.5) {
		t.Errorf("usage %+v; want 1.5", u)
	}
}

// A record added to the history after the checkpoint, whose
// EnteredHistoryTime is older than every record read so far (a job that
// stayed in the queue after it finished, never seen there by a pass), is
// after the log position, so it is charged.
func TestReconcileLateRecordByInsertionOrder(t *testing.T) {
	e := newEnv(t)
	e.finish(hist(t, 2, "bob", "ProjA", 3600, 1, t0.Add(-time.Minute)))
	r := e.reconciler(ReconcilerOptions{})
	e.pass(r)
	e.clock.Add(time.Hour)
	e.finish(hist(t, 1, "alice", "ProjA", 7200, 1, t0.Add(-48*time.Hour)))
	res := e.pass(r)
	if res.Charged != 1 || res.HistoryRead != 1 || res.Fallback {
		t.Errorf("pass %+v; want the late record read and charged from the log", res)
	}
	if u := e.usage("ProjA", ""); !near(u.NodeHours, 3) || u.Jobs != 2 {
		t.Errorf("usage %+v; want 3 node-hours over 2 jobs", u)
	}
}

// The log has rotated past the checkpoint: the history is read by time
// from the fallback window, only jobs the ledger lacks are charged, and
// the log is followed from the end taken before that read.
func TestReconcileRotatedPastCheckpoint(t *testing.T) {
	e := newEnv(t)
	for i := 1; i <= 3; i++ {
		e.finish(hist(t, i, "alice", "ProjA", 3600, 1, t0.Add(time.Duration(i-30)*time.Hour)))
	}
	r := e.reconciler(ReconcilerOptions{FallbackWindow: 6 * time.Hour})
	e.pass(r)
	// Records 4-6 are added, then the first four rotate away: record 4
	// is lost, the log no longer holds the checkpoint's position.
	e.finish(
		hist(t, 4, "alice", "ProjA", 3600, 1, t0.Add(-40*time.Hour)),
		hist(t, 5, "alice", "ProjA", 3600, 1, t0.Add(-27*time.Hour)),
		hist(t, 6, "alice", "ProjA", 3600, 1, t0.Add(-26*time.Hour)),
		// Before the window (6 h before record 3's -27 h): not read.
		hist(t, 10, "alice", "ProjA", 3600, 1, t0.Add(-34*time.Hour)),
	)
	e.rotate(4)
	res := e.pass(r)
	if !res.Fallback || res.Charged != 2 {
		t.Fatalf("pass %+v; want a fallback charging records 5 and 6", res)
	}
	if n := e.ledgerJobs(); n != 5 {
		t.Errorf("ledger has %d jobs; want 5", n)
	}
	// The log goes on from its end.
	e.finish(hist(t, 7, "alice", "ProjA", 3600, 1, t0))
	if res := e.pass(r); res.Fallback || res.Charged != 1 || res.HistoryRead != 1 {
		t.Errorf("pass %+v; want record 7 from the log", res)
	}

	// htcondordb restarts after a crash: a new epoch, every cursor lost.
	e.log.mu.Lock()
	e.log.epoch++
	e.log.mu.Unlock()
	e.finish(hist(t, 8, "alice", "ProjA", 3600, 1, t0.Add(time.Minute)))
	if res := e.pass(r); !res.Fallback || res.Charged != 1 {
		t.Errorf("pass after the crash %+v; want a fallback charging only record 8", res)
	}
	if u := e.usage("ProjA", ""); u.Jobs != 7 {
		t.Errorf("usage %+v; want 7 jobs, none twice", u)
	}
	// The pages after the fallback repeat nothing.
	e.finish(hist(t, 9, "alice", "ProjA", 3600, 1, t0.Add(2*time.Minute)))
	if res := e.pass(r); res.Fallback || res.Charged != 1 {
		t.Errorf("pass %+v; want record 9 from the log", res)
	}
}

// A pass that stops at MaxPages leaves the rest, and records added
// meanwhile, to the next.
func TestReconcilePacing(t *testing.T) {
	e := newEnv(t)
	for i := 1; i <= 10; i++ {
		e.finish(hist(t, i, "alice", "ProjA", 3600, 1, t0.Add(time.Duration(i-20)*time.Hour)))
	}
	r := e.reconciler(ReconcilerOptions{PageSize: 2, MaxPages: 2})
	var got []int
	for pass := 1; pass <= 10; pass++ {
		res := e.pass(r)
		got = append(got, res.Charged)
		if pass == 1 {
			e.finish(hist(t, 11, "alice", "ProjA", 3600, 1, t0.Add(-30*time.Hour)))
		}
		if !res.Behind {
			break
		}
	}
	if fmt.Sprint(got) != "[4 4 3]" {
		t.Errorf("charged per pass %v; want [4 4 3]", got)
	}
	if n := e.ledgerJobs(); n != 11 {
		t.Errorf("ledger has %d jobs; want 11", n)
	}
}

// A checkpoint from before the history log (a time watermark only)
// starts with a time-ordered read, then follows the log.
func TestReconcileUpgradeFromWatermark(t *testing.T) {
	e := newEnv(t)
	old := hist(t, 1, "alice", "ProjA", 3600, 1, t0.Add(-2*time.Hour))
	e.finish(old, hist(t, 2, "alice", "ProjA", 3600, 1, t0.Add(-time.Hour)))
	r := e.reconciler(ReconcilerOptions{FallbackWindow: 3 * time.Hour})
	// Job 1 was charged under the old checkpoint.
	en, _ := r.entry(old, t0)
	if err := e.db.Write(context.Background(), LedgerTable, map[string]string{
		en.Key:        encodeEntry(en),
		checkpointKey: encodeCheckpoint(Checkpoint{Watermark: t0.Add(-90 * time.Minute).Unix(), Charged: 1}),
	}, nil); err != nil {
		t.Fatal(err)
	}
	if res := e.pass(r); !res.Fallback || res.Charged != 1 {
		t.Errorf("pass %+v; want a fallback charging job 2 only", res)
	}
	e.finish(hist(t, 3, "alice", "ProjA", 3600, 1, t0))
	if res := e.pass(r); res.Fallback || res.Charged != 1 {
		t.Errorf("pass %+v; want job 3 from the log", res)
	}
	if n := e.ledgerJobs(); n != 3 {
		t.Errorf("ledger has %d jobs; want 3", n)
	}
}

func TestReconcileDepartedNeverInHistory(t *testing.T) {
	e := newEnv(t)
	e.mirror.add(TableJobs, running(t, 1, "alice", "ProjA", 0, 1, t0.Add(-2*time.Hour)))
	r := e.reconciler(ReconcilerOptions{DepartedTTL: 24 * time.Hour})
	e.pass(r)
	e.mirror.remove(TableJobs, "ap#1.0#1")
	if res := e.pass(r); res.Departed != 1 {
		t.Errorf("pass %+v; want 1 departed", res)
	}
	e.clock.Add(23 * time.Hour)
	if res := e.pass(r); res.FromSnapshot != 0 {
		t.Errorf("charged from the snapshot before the TTL: %+v", res)
	}
	e.clock.Add(2 * time.Hour)
	res := e.pass(r)
	if res.FromSnapshot != 1 || res.Charged != 1 {
		t.Errorf("pass %+v; want the job charged from its snapshot", res)
	}
	if u := e.usage("ProjA", ""); !near(u.NodeHours, 2) || u.Jobs != 1 || u.RunningJobs != 0 {
		t.Errorf("usage %+v; want 2 node-hours from the snapshot", u)
	}
}
