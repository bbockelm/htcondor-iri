package metrics

import (
	"context"
	"fmt"
	"math"
	"strings"

	"github.com/PelicanPlatform/classad/classad"
)

// HistoryMirror reads htcondordb's mirror of the schedd's history in
// order: htcondor.LocatorMirror is one.
type HistoryMirror interface {
	// Ascending returns the limit rows of table matching constraint with
	// the smallest numeric orderAttr, smallest first, projected to attrs.
	Ascending(ctx context.Context, table, constraint string, attrs []string, orderAttr string, limit int) ([]*classad.ClassAd, error)
}

// Follower settings.
const (
	historyTable     = "history"
	historyOrderAttr = "EnteredHistoryTime"
	// followOverlap is how far before its watermark each read starts, for
	// records that enter the history with an older EnteredHistoryTime
	// than one already read; the records read in it are not counted twice.
	followOverlap = 600
	followPage    = 1000
	followPages   = 20
)

// followAttrs is the projection of a history read.
var followAttrs = []string{
	"ClusterId", "ProcId", "QDate", "GlobalJobId", "JobStatus", "ExitCode", "ExitBySignal",
	historyOrderAttr, "IriJob", "IriTask", "IriTaskOp", "IriResource", "RemoteWallClockTime", "RequestCpus",
}

// followConstraint selects the API's jobs and tasks; a CE's routed copies
// are left out.
const followConstraint = "(IriJob =?= true || IriTask =?= true) && RoutedFromJobId =?= undefined"

// follower counts the API's jobs and tasks as they enter the history.
// Its watermark is the newest EnteredHistoryTime it has read, stored
// with the counters, so a restarted server goes on from there.
type follower struct {
	m      *Metrics
	mirror HistoryMirror
	mark   int64
	start  int64            // the watermark the process started from: what it covers was counted before
	read   bool             // a read has been made since the process started
	seen   map[string]int64 // records read in the overlap, by key -> EnteredHistoryTime
}

func newFollower(m *Metrics, mirror HistoryMirror) *follower {
	return &follower{m: m, mirror: mirror, seen: map[string]int64{}}
}

// poll reads what entered the history since the watermark and counts it.
// The first read of a process starts just after the stored watermark; a
// follower with no watermark starts at now, so the history before the
// server first ran is not counted.
func (f *follower) poll(ctx context.Context, now int64) error {
	if f.mirror == nil {
		return nil
	}
	if f.mark == 0 {
		f.mark, f.start = now, now
		f.read = true
		return nil
	}
	if !f.read {
		f.start = f.mark
	}
	f.read = true
	floor := max(f.mark-followOverlap, f.start+1)
	for range followPages {
		cons := fmt.Sprintf("(%s) && %s >= %d", followConstraint, historyOrderAttr, floor)
		ads, err := f.mirror.Ascending(ctx, historyTable, cons, followAttrs, historyOrderAttr, followPage)
		if err != nil {
			return fmt.Errorf("reading the history: %w", err)
		}
		fresh := 0
		for _, ad := range ads {
			t, _ := ad.EvaluateAttrInt(historyOrderAttr)
			floor = max(floor, t)
			key := recordKey(ad)
			if _, dup := f.seen[key]; dup || key == "" || t <= f.start {
				continue
			}
			f.seen[key] = t
			f.mark = max(f.mark, t)
			f.count(ad)
			fresh++
		}
		if len(ads) < followPage || fresh == 0 {
			break
		}
	}
	for k, t := range f.seen {
		if t < f.mark-followOverlap {
			delete(f.seen, k)
		}
	}
	return nil
}

// recordKey names a history record: its GlobalJobId, else
// cluster.proc#qdate.
func recordKey(ad *classad.ClassAd) string {
	if g, ok := ad.EvaluateAttrString("GlobalJobId"); ok && g != "" {
		return g
	}
	c, ok1 := ad.EvaluateAttrInt("ClusterId")
	p, ok2 := ad.EvaluateAttrInt("ProcId")
	q, _ := ad.EvaluateAttrInt("QDate")
	if !ok1 || !ok2 {
		return ""
	}
	return fmt.Sprintf("%d.%d#%d", c, p, q)
}

// Finished outcomes.
const (
	FinishedCompleted = "completed"
	FinishedFailed    = "failed"
	FinishedCanceled  = "canceled"
)

// FinishedOutcome is how a job or task that left the queue ended:
// removed is canceled; completed with exit code 0 and no signal is
// completed; anything else failed.
func FinishedOutcome(ad *classad.ClassAd) string {
	st, _ := ad.EvaluateAttrInt("JobStatus")
	if st == 3 {
		return FinishedCanceled
	}
	code, ok := ad.EvaluateAttrInt("ExitCode")
	signal, _ := ad.EvaluateAttrBool("ExitBySignal")
	if st == 4 && ok && code == 0 && !signal {
		return FinishedCompleted
	}
	return FinishedFailed
}

// CoreSeconds is a finished job's wall time times its cores.
func CoreSeconds(ad *classad.ClassAd) float64 {
	wall, _ := ad.EvaluateAttrNumber("RemoteWallClockTime")
	cpus, _ := ad.EvaluateAttrNumber("RequestCpus")
	if wall < 0 || math.IsNaN(wall) {
		wall = 0
	}
	if cpus < 1 || math.IsNaN(cpus) {
		cpus = 1
	}
	return wall * cpus
}

func (f *follower) count(ad *classad.ClassAd) {
	m := f.m
	if task, _ := ad.EvaluateAttrBool("IriTask"); task {
		op, _ := ad.EvaluateAttrString("IriTaskOp")
		if op == "" || strings.ContainsAny(op, " \t\n") {
			op = Other
		}
		m.tasksFin.WithLabelValues(m.ops.value(op), FinishedOutcome(ad)).Inc()
		return
	}
	res, _ := ad.EvaluateAttrString("IriResource")
	res = m.resources.value(res)
	m.finished.WithLabelValues(res, FinishedOutcome(ad)).Inc()
	m.coreSecs.WithLabelValues(res).Add(CoreSeconds(ad))
}
