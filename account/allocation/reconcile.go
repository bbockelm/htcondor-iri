package allocation

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"time"

	"github.com/PelicanPlatform/classad/classad"
)

// Mirror tables in htcondordb's ScheddSync mode.
const (
	TableJobs    = "jobs"
	TableHistory = "history"
)

// historyOrderAttr orders the history: htcondordb stamps it on every
// record, from the job's own terminal-status transition.
const historyOrderAttr = "EnteredHistoryTime"

// Mirror reads the htcondordb mirror of the schedd's queue and history.
type Mirror interface {
	// Query returns the rows of table matching constraint, projected to
	// attrs, at most limit of them.
	Query(ctx context.Context, table, constraint string, attrs []string, limit int) ([]*classad.ClassAd, error)
	// Ascending returns the limit rows of table matching constraint with
	// the smallest numeric orderAttr, smallest first, projected to attrs.
	Ascending(ctx context.Context, table, constraint string, attrs []string, orderAttr string, limit int) ([]*classad.ClassAd, error)
}

// Rule is the accounting rule.
type Rule struct {
	// Attribute is the job attribute naming the project (ProjectName).
	Attribute string
	// CoresPerNode converts core-hours to node-hours; 0 counts each job
	// as one node.
	CoresPerNode int
}

func (r Rule) attr() string {
	if r.Attribute == "" {
		return "ProjectName"
	}
	return r.Attribute
}

// NodeHours is what a job of cpus cores charges for seconds of wall time.
func (r Rule) NodeHours(seconds, cpus float64) float64 {
	if cpus < 1 || math.IsNaN(cpus) || math.IsInf(cpus, 0) {
		cpus = 1
	}
	if r.CoresPerNode > 0 {
		return seconds * cpus / 3600 / float64(r.CoresPerNode)
	}
	return seconds / 3600
}

// Basis says how usage is computed, for people.
func (r Rule) Basis() string {
	if r.CoresPerNode > 0 {
		return fmt.Sprintf("RemoteWallClockTime x RequestCpus, in hours, divided by %d cores per node, over finished jobs and the jobs in the queue so far", r.CoresPerNode)
	}
	return "RemoteWallClockTime in hours, each job counting as one node, over finished jobs and the jobs in the queue so far"
}

// charge is what one job ad has used: seconds of wall time and its cores.
func (r Rule) charge(ad *classad.ClassAd, now time.Time) (wall, cpus float64) {
	wall = number(ad, "RemoteWallClockTime")
	cpus = number(ad, "RequestCpus")
	if cpus < 1 {
		cpus = 1
	}
	// A running job's current run is not in RemoteWallClockTime yet.
	if st, _ := ad.EvaluateAttrInt("JobStatus"); st == 2 || st == 6 || st == 7 {
		start := number(ad, "ShadowBday")
		if start <= 0 {
			start = number(ad, "JobCurrentStartDate")
		}
		if start > 0 && float64(now.Unix()) > start {
			wall += float64(now.Unix()) - start
		}
	}
	return wall, cpus
}

func (r Rule) amounts(wall, cpus float64) (node, core, job float64) {
	return r.NodeHours(wall, cpus), wall * cpus / 3600, wall / 3600
}

func number(ad *classad.ClassAd, attr string) float64 {
	v, ok := ad.EvaluateAttrNumber(attr)
	if !ok || v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return v
}

// ReconcilerOptions configures NewReconciler.
type ReconcilerOptions struct {
	Store  *Store
	Mirror Mirror
	Rule   Rule
	// PageSize is how many history records one ledger write holds.
	// Default 500.
	PageSize int
	// Overlap is how far before the checkpoint each pass rereads the
	// history, for records the mirror wrote late. Default 10 minutes.
	Overlap time.Duration
	// MaxPages caps the history pages one pass reads; a pass that stops
	// there leaves the rest to the next. With PageSize and the interval
	// between passes, it is the reconciler's pacing toward htcondordb.
	// Default 200.
	MaxPages int
	// QueueLimit caps the queue rows one pass reads. Default 100000.
	QueueLimit int
	// DepartedTTL is how long a job that left the queue may stay missing
	// from the history before it is charged from its last queue
	// snapshot. Default 7 days.
	DepartedTTL time.Duration
	// Enforcer, when set, acts on the balances after each pass.
	Enforcer Enforcer
	// Now is the clock; nil means time.Now.
	Now    func() time.Time
	Logger *slog.Logger
}

// Enforcer acts on the projects' balances after a reconciler pass.
type Enforcer interface {
	Enforce(ctx context.Context) error
}

// Reconciler folds finished jobs into the ledger and keeps the running
// table current.
//
// Each job is charged once: its ledger key is derived from its
// GlobalJobId, and a write replaces the ad under the same key. A pass
// reads the history from the checkpoint (less Overlap) in ascending
// EnteredHistoryTime order, a page at a time; each page's new entries and
// the advanced checkpoint are written in one transaction. A pass that
// stops part way leaves a checkpoint the next pass resumes from, and
// rereading what was already charged writes nothing.
//
// A job that leaves the queue with an EnteredHistoryTime older than the
// checkpoint (one that stayed in the queue after it finished) is found by
// its GlobalJobId: the running table remembers every job seen in the
// queue until the history has it.
type Reconciler struct {
	o   ReconcilerOptions
	log *slog.Logger
}

// NewReconciler returns a Reconciler.
func NewReconciler(o ReconcilerOptions) (*Reconciler, error) {
	if o.Store == nil || o.Mirror == nil {
		return nil, errors.New("allocation: Store and Mirror are required")
	}
	if o.PageSize <= 0 {
		o.PageSize = 500
	}
	if o.Overlap <= 0 {
		o.Overlap = 10 * time.Minute
	}
	if o.MaxPages <= 0 {
		o.MaxPages = 200
	}
	if o.QueueLimit <= 0 {
		o.QueueLimit = 100000
	}
	if o.DepartedTTL <= 0 {
		o.DepartedTTL = 7 * 24 * time.Hour
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	log := o.Logger
	if log == nil {
		log = slog.Default()
	}
	return &Reconciler{o: o, log: log}, nil
}

// PassResult reports one pass.
type PassResult struct {
	// HistoryRead is the history records read; Charged the new ledger
	// entries among them (and from departed jobs).
	HistoryRead int `json:"history_read"`
	Charged     int `json:"charged"`
	// Queue is the jobs in the queue with usage; Departed those that
	// left the queue and are not in the history yet.
	Queue    int `json:"queue"`
	Departed int `json:"departed"`
	// FromSnapshot is the departed jobs charged from their last queue
	// snapshot after DepartedTTL.
	FromSnapshot int `json:"from_snapshot"`
	// Behind: the pass stopped at MaxPages with more history to read.
	Behind     bool       `json:"behind,omitempty"`
	Checkpoint Checkpoint `json:"checkpoint"`
}

var (
	historyAttrs = []string{"GlobalJobId", "ClusterId", "ProcId", "QDate", "Owner", "RemoteWallClockTime", "RequestCpus", historyOrderAttr}
	queueAttrs   = []string{"GlobalJobId", "ClusterId", "ProcId", "Owner", "RemoteWallClockTime", "RequestCpus", "JobStatus", "ShadowBday", "JobCurrentStartDate", "QDate"}
)

// jobKey is the ledger key of a job ad: its GlobalJobId, or
// "cluster.proc#qdate" when it has none.
func jobKey(ad *classad.ClassAd) (key, gjid string, cluster, proc int64, ok bool) {
	cluster, _ = ad.EvaluateAttrInt("ClusterId")
	proc, _ = ad.EvaluateAttrInt("ProcId")
	gjid = str(ad, "GlobalJobId")
	if gjid != "" {
		return "job:" + gjid, gjid, cluster, proc, true
	}
	q, qok := ad.EvaluateAttrInt("QDate")
	if !qok || cluster <= 0 {
		return "", "", 0, 0, false
	}
	return fmt.Sprintf("job:%d.%d#%d", cluster, proc, q), "", cluster, proc, true
}

func (r *Reconciler) constraint() string {
	return fmt.Sprintf("%s isnt undefined && %s != \"\" && IriTask =!= true", r.o.Rule.attr(), r.o.Rule.attr())
}

// Pass runs one reconciliation.
func (r *Reconciler) Pass(ctx context.Context) (PassResult, error) {
	now := r.o.Now().UTC().Truncate(time.Second)
	var res PassResult
	cp, err := r.o.Store.Checkpoint(ctx)
	if err != nil {
		return res, err
	}
	attr := r.o.Rule.attr()

	// The queue first: a job that leaves it during the pass is then in
	// the history this pass reads, or the next.
	qads, err := r.o.Mirror.Query(ctx, TableJobs,
		"("+r.constraint()+") && (JobStatus == 2 || JobStatus == 6 || JobStatus == 7 || RemoteWallClockTime > 0)",
		append([]string{attr}, queueAttrs...), r.o.QueueLimit)
	if err != nil {
		return res, fmt.Errorf("reading the queue: %w", err)
	}
	if len(qads) >= r.o.QueueLimit {
		r.log.Warn("allocation reconciler: the queue read was truncated; running usage is incomplete", "limit", r.o.QueueLimit)
	}
	queue := map[string]Accrual{}
	for _, ad := range qads {
		key, gjid, cluster, proc, ok := jobKey(ad)
		if !ok {
			continue
		}
		wall, cpus := r.o.Rule.charge(ad, now)
		node, core, job := r.o.Rule.amounts(wall, cpus)
		st, _ := ad.EvaluateAttrInt("JobStatus")
		queue[key] = Accrual{
			Key: key, Project: str(ad, attr), Owner: str(ad, "Owner"),
			NodeHours: node, CoreHours: core, JobHours: job,
			GlobalJobID: gjid, ClusterID: cluster, ProcID: proc, Running: st == 2, AsOf: now,
		}
	}

	// The history, from the checkpoint less the overlap.
	from := cp.Watermark - int64(r.o.Overlap/time.Second)
	if from < 0 {
		from = 0
	}
	existing, err := r.ledgerKeys(ctx, from)
	if err != nil {
		return res, err
	}
	seen := map[string]bool{}
	cursor := from
	watermark := cp.Watermark
	for page := 1; ; page++ {
		ads, err := r.o.Mirror.Ascending(ctx, TableHistory,
			fmt.Sprintf("(%s) && %s >= %d", r.constraint(), historyOrderAttr, cursor),
			append([]string{attr}, historyAttrs...), historyOrderAttr, r.o.PageSize)
		if err != nil {
			return res, fmt.Errorf("reading the history: %w", err)
		}
		full := len(ads) >= r.o.PageSize
		maxT := cursor
		for _, ad := range ads {
			if t, ok := ad.EvaluateAttrInt(historyOrderAttr); ok && t > maxT {
				maxT = t
			}
		}
		next := maxT
		if full && maxT == cursor {
			// A whole page in one second: read that second in full.
			ads, err = r.o.Mirror.Query(ctx, TableHistory,
				fmt.Sprintf("(%s) && %s == %d", r.constraint(), historyOrderAttr, cursor),
				append([]string{attr}, historyAttrs...), 0)
			if err != nil {
				return res, fmt.Errorf("reading the history: %w", err)
			}
			next = cursor + 1
		}
		puts := map[string]string{}
		for _, ad := range ads {
			res.HistoryRead++
			e, ok := r.entry(ad, now)
			if !ok {
				continue
			}
			seen[e.Key] = true
			if existing[e.Key] {
				continue
			}
			existing[e.Key] = true
			puts[e.Key] = encodeEntry(e)
		}
		// Every record below next has been read (all of them, when this
		// was the last page).
		if !full {
			next = maxT + 1
		}
		if next > watermark {
			watermark = next
		}
		cp.Watermark = watermark
		cp.Charged += int64(len(puts))
		cp.LastPass = now
		puts[checkpointKey] = encodeCheckpoint(cp)
		if err := r.o.Store.db.Write(ctx, LedgerTable, puts, nil); err != nil {
			return res, fmt.Errorf("writing %s: %w", LedgerTable, err)
		}
		res.Charged += len(puts) - 1
		if !full {
			break
		}
		if page >= r.o.MaxPages {
			res.Behind = true
			r.log.Info("allocation reconciler: page limit reached; the next pass continues", "pages", page, "watermark", watermark)
			break
		}
		cursor = next
	}

	// Jobs remembered from the queue that are neither in it nor in the
	// history this pass read.
	prev, err := r.o.Store.Accruals(ctx, "")
	if err != nil {
		return res, err
	}
	var missing []Accrual
	var deletes []string
	for _, a := range prev {
		switch {
		case seen[a.Key]:
			deletes = append(deletes, a.Key)
		case queue[a.Key].Key != "":
		default:
			missing = append(missing, a)
		}
	}
	found, err := r.lookupHistory(ctx, missing)
	if err != nil {
		return res, err
	}
	puts := map[string]string{}
	ledger := map[string]string{}
	for _, a := range missing {
		if ad, ok := found[a.Key]; ok {
			if e, ok := r.entry(ad, now); ok {
				ledger[e.Key] = encodeEntry(e)
			}
			deletes = append(deletes, a.Key)
			continue
		}
		if a.Departed.IsZero() {
			a.Departed = now
		}
		if now.Sub(a.Departed) >= r.o.DepartedTTL {
			ledger[a.Key] = encodeEntry(Entry{
				Key: a.Key, Kind: KindJob, Project: a.Project, Owner: a.Owner,
				NodeHours: a.NodeHours, CoreHours: a.CoreHours, JobHours: a.JobHours,
				ChargedAt: a.AsOf, GlobalJobID: a.GlobalJobID, ClusterID: a.ClusterID, ProcID: a.ProcID,
				RecordedAt: now, Source: "queue",
			})
			deletes = append(deletes, a.Key)
			res.FromSnapshot++
			continue
		}
		a.Running = false
		puts[a.Key] = encodeAccrual(a)
		res.Departed++
	}
	if len(ledger) > 0 {
		// Charged with replacement: a job already in the ledger is
		// written again with the same values.
		cp.Charged += int64(len(ledger))
		ledger[checkpointKey] = encodeCheckpoint(cp)
		if err := r.o.Store.db.Write(ctx, LedgerTable, ledger, nil); err != nil {
			return res, fmt.Errorf("writing %s: %w", LedgerTable, err)
		}
		res.Charged += len(ledger) - 1
	}
	for key, a := range queue {
		if seen[key] {
			// In the history already: charged there.
			continue
		}
		puts[key] = encodeAccrual(a)
		res.Queue++
	}
	if err := r.o.Store.db.Write(ctx, RunningTable, puts, deletes); err != nil {
		return res, fmt.Errorf("writing %s: %w", RunningTable, err)
	}
	res.Checkpoint = cp
	if r.o.Enforcer != nil {
		if err := r.o.Enforcer.Enforce(ctx); err != nil {
			r.log.Warn("allocation enforcement failed", "error", err)
		}
	}
	return res, nil
}

// entry is the ledger entry of a history ad.
func (r *Reconciler) entry(ad *classad.ClassAd, now time.Time) (Entry, bool) {
	key, gjid, cluster, proc, ok := jobKey(ad)
	if !ok {
		return Entry{}, false
	}
	project := str(ad, r.o.Rule.attr())
	if project == "" {
		return Entry{}, false
	}
	wall := number(ad, "RemoteWallClockTime")
	cpus := number(ad, "RequestCpus")
	if cpus < 1 {
		cpus = 1
	}
	node, core, job := r.o.Rule.amounts(wall, cpus)
	ht, _ := ad.EvaluateAttrInt(historyOrderAttr)
	charged := time.Unix(ht, 0).UTC()
	if ht <= 0 {
		charged = now
	}
	return Entry{
		Key: key, Kind: KindJob, Project: project, Owner: str(ad, "Owner"),
		NodeHours: node, CoreHours: core, JobHours: job, ChargedAt: charged, HistoryTime: ht,
		GlobalJobID: gjid, ClusterID: cluster, ProcID: proc, RecordedAt: now, Source: "history",
	}, true
}

// ledgerKeys returns the keys of the job entries whose history record
// entered the history at or after from.
func (r *Reconciler) ledgerKeys(ctx context.Context, from int64) (map[string]bool, error) {
	rows, err := r.o.Store.db.Query(ctx, LedgerTable,
		fmt.Sprintf("MyType == %s && Kind == %s && HistoryTime >= %d", quote(usageType), quote(KindJob), from), 0)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", LedgerTable, err)
	}
	keys := make(map[string]bool, len(rows))
	for _, row := range rows {
		ad, err := parseAd(row)
		if err != nil {
			return nil, err
		}
		keys[str(ad, "Id")] = true
	}
	return keys, nil
}

// lookupHistory finds the history records of jobs by GlobalJobId, in
// batches.
func (r *Reconciler) lookupHistory(ctx context.Context, jobs []Accrual) (map[string]*classad.ClassAd, error) {
	found := map[string]*classad.ClassAd{}
	const batch = 100
	for i := 0; i < len(jobs); i += batch {
		var ors []string
		for _, a := range jobs[i:min(i+batch, len(jobs))] {
			if a.GlobalJobID != "" {
				ors = append(ors, "GlobalJobId == "+quote(a.GlobalJobID))
			} else {
				ors = append(ors, fmt.Sprintf("(ClusterId == %d && ProcId == %d)", a.ClusterID, a.ProcID))
			}
		}
		if len(ors) == 0 {
			continue
		}
		ads, err := r.o.Mirror.Query(ctx, TableHistory,
			"("+r.constraint()+") && ("+strings.Join(ors, " || ")+")",
			append([]string{r.o.Rule.attr()}, historyAttrs...), 0)
		if err != nil {
			return nil, fmt.Errorf("reading the history: %w", err)
		}
		for _, ad := range ads {
			if key, _, _, _, ok := jobKey(ad); ok {
				found[key] = ad
			}
		}
	}
	return found, nil
}

// Run passes every interval until ctx ends, the first at once. Each
// pass's outcome is logged.
func (r *Reconciler) Run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		res, err := r.Pass(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			r.log.Warn("allocation reconciler pass failed; the next pass resumes from the checkpoint", "error", err)
		} else {
			r.log.Info("allocation reconciler pass", "history_read", res.HistoryRead, "charged", res.Charged,
				"queue", res.Queue, "departed", res.Departed, "watermark", res.Checkpoint.Watermark)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
