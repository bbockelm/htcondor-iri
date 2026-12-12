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

// Reserve is the node-hours a queued job reserves: for a job submitted
// through the API (IriJob), idle or held other than by the HoldEnforcer,
// that declares a wall-time limit (AllowedExecuteDuration, which
// attributes.duration sets), that limit at its size. A run may use the
// whole limit again, so time already used does not reduce it. Other jobs
// reserve nothing.
func (r Rule) Reserve(ad *classad.ClassAd) float64 {
	if !IsIriJob(ad) {
		return 0
	}
	st, _ := ad.EvaluateAttrInt("JobStatus")
	if st != 1 && st != 5 {
		return 0
	}
	if st == 5 && strings.HasPrefix(str(ad, "HoldReason"), HoldReasonPrefix) {
		return 0
	}
	dur := number(ad, "AllowedExecuteDuration")
	if dur <= 0 {
		return 0
	}
	return r.NodeHours(dur, number(ad, "RequestCpus"))
}

// AttrIriJob is the job attribute the API sets to true on every compute
// job it submits (jobspec.AttrIriJob); filesystem task jobs do not carry
// it. Only such jobs reserve node-hours, and only they are held or
// released by the HoldEnforcer.
const AttrIriJob = "IriJob"

// iriJobConstraint selects jobs submitted through the API, task jobs
// left out.
const iriJobConstraint = AttrIriJob + " =?= true && IriTask =!= true"

// IsIriJob reports whether ad is a compute job submitted through the API.
func IsIriJob(ad *classad.ClassAd) bool {
	is, _ := ad.EvaluateAttrBool(AttrIriJob)
	task, _ := ad.EvaluateAttrBool("IriTask")
	return is && !task
}

// LogRecord is one history record and the log position just after it.
type LogRecord struct {
	Ad     *classad.ClassAd
	Cursor []byte
}

// LogPage is what one read of the history log returns.
type LogPage struct {
	// Records, oldest first.
	Records []LogRecord
	// Reset: the cursor no longer names a position in the log (the
	// records after it were rotated away, the history was truncated, or
	// htcondordb restarted after a crash), and Records start at the
	// oldest record the log still holds. A read with no cursor starts
	// that way too.
	Reset bool
	// CaughtUp: nothing was added after the last record.
	CaughtUp bool
}

// HistoryLog reads the schedd's history in the order htcondordb added
// the records: its watch log of the history archive, whose cursor is a
// durable position.
type HistoryLog interface {
	// Head returns the position at the end of the log.
	Head(ctx context.Context) ([]byte, error)
	// Read returns at most max records added after cursor (nil: from the
	// oldest record held).
	Read(ctx context.Context, cursor []byte, max int) (LogPage, error)
}

// ReconcilerOptions configures NewReconciler.
type ReconcilerOptions struct {
	Store  *Store
	Mirror Mirror
	// Log reads the history in the order its records were added.
	Log  HistoryLog
	Rule Rule
	// PageSize is how many history records one ledger write holds.
	// Default 500.
	PageSize int
	// MaxPages caps the history pages one pass reads; a pass that stops
	// there leaves the rest to the next. With PageSize and the interval
	// between passes, it is the reconciler's pacing toward htcondordb.
	// Default 200.
	MaxPages int
	// FallbackWindow is how far back, from the newest EnteredHistoryTime
	// read, the history is read by time when the log has lost the
	// checkpoint's position. Default 1 day.
	FallbackWindow time.Duration
	// QueueLimit caps the queue rows one pass reads. Default 100000.
	QueueLimit int
	// DepartedTTL is how long a job that left the queue may stay missing
	// from the history before it is charged from its last queue
	// snapshot. Default 7 days.
	DepartedTTL time.Duration
	// Enforcer, when set, acts on the balances after each pass.
	Enforcer Enforcer
	// Observe, when set, is told of each pass Run makes: its result, its
	// error and how long it took.
	Observe func(res PassResult, err error, took time.Duration)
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
// The history is read in the order htcondordb added its records, from
// the position the checkpoint holds, a page at a time; each page's
// entries and the advanced checkpoint are written in one transaction. A
// record added late with an old EnteredHistoryTime is still after the
// position, so it is read. A pass cut short, or stopped at MaxPages,
// leaves the checkpoint at the last page written, and the next pass goes
// on from there.
//
// When the log has lost the position, the reconciler takes the log's
// end, reads the history by EnteredHistoryTime from FallbackWindow before
// the newest record it had read, charging only jobs not in the ledger,
// then follows the log from that end.
//
// Each job is charged once: its ledger key is derived from its
// GlobalJobId, and a write replaces the ad under the same key.
type Reconciler struct {
	o   ReconcilerOptions
	log *slog.Logger
}

// NewReconciler returns a Reconciler.
func NewReconciler(o ReconcilerOptions) (*Reconciler, error) {
	if o.Store == nil || o.Mirror == nil || o.Log == nil {
		return nil, errors.New("allocation: Store, Mirror and Log are required")
	}
	if o.PageSize <= 0 {
		o.PageSize = 500
	}
	if o.MaxPages <= 0 {
		o.MaxPages = 200
	}
	if o.FallbackWindow <= 0 {
		o.FallbackWindow = 24 * time.Hour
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
	// Queue is the jobs in the queue with usage or a reservation;
	// Departed those that left the queue and are not in the history yet.
	Queue    int `json:"queue"`
	Departed int `json:"departed"`
	// FromSnapshot is the departed jobs charged from their last queue
	// snapshot after DepartedTTL.
	FromSnapshot int `json:"from_snapshot"`
	// Fallback: the log had lost the checkpoint's position and the
	// history was read by time.
	Fallback bool `json:"fallback,omitempty"`
	// Behind: the pass stopped at MaxPages with more history to read.
	Behind     bool       `json:"behind,omitempty"`
	Checkpoint Checkpoint `json:"checkpoint"`
}

var (
	historyAttrs = []string{"GlobalJobId", "ClusterId", "ProcId", "QDate", "Owner", "RemoteWallClockTime", "RequestCpus", historyOrderAttr}
	queueAttrs   = []string{"GlobalJobId", "ClusterId", "ProcId", "Owner", "RemoteWallClockTime", "RequestCpus", "JobStatus",
		"ShadowBday", "JobCurrentStartDate", "QDate", "AllowedExecuteDuration", "HoldReason", AttrIriJob, "IriTask"}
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

// JobKey is the ledger and running-table key of a job ad.
func JobKey(ad *classad.ClassAd) (string, bool) {
	k, _, _, _, ok := jobKey(ad)
	return k, ok
}

func (r *Reconciler) constraint() string {
	return fmt.Sprintf("%s isnt undefined && %s != \"\" && IriTask =!= true", r.o.Rule.attr(), r.o.Rule.attr())
}

// charged reports whether a history ad is one the ledger charges.
func (r *Reconciler) charged(ad *classad.ClassAd) bool {
	if t, _ := ad.EvaluateAttrBool("IriTask"); t {
		return false
	}
	return str(ad, r.o.Rule.attr()) != ""
}

// pass is the state of one Pass.
type pass struct {
	now  time.Time
	cp   Checkpoint
	res  PassResult
	seen map[string]bool
}

// Pass runs one reconciliation.
func (r *Reconciler) Pass(ctx context.Context) (PassResult, error) {
	p := &pass{now: r.o.Now().UTC().Truncate(time.Second), seen: map[string]bool{}}
	var err error
	if p.cp, err = r.o.Store.Checkpoint(ctx); err != nil {
		return p.res, err
	}

	// The queue first: a job that leaves it during the pass is then in
	// the history this pass reads, or the next.
	queue, err := r.readQueue(ctx, p.now)
	if err != nil {
		return p.res, err
	}

	// A checkpoint with a time watermark and no log position predates
	// the log: start from a time-ordered read.
	if len(p.cp.Cursor) == 0 && len(p.cp.FallbackHead) == 0 && p.cp.Watermark > 0 {
		if err := r.startFallback(ctx, p, "the checkpoint has no history log position"); err != nil {
			return p.res, err
		}
	}
	if len(p.cp.FallbackHead) > 0 {
		if err := r.fallback(ctx, p); err != nil {
			return p.res, err
		}
	} else if err := r.followLog(ctx, p); err != nil {
		return p.res, err
	}

	if err := r.refreshQueue(ctx, p, queue); err != nil {
		return p.res, err
	}
	p.res.Checkpoint = p.cp
	if r.o.Enforcer != nil {
		if err := r.o.Enforcer.Enforce(ctx); err != nil {
			r.log.Warn("allocation enforcement failed", "error", err)
		}
	}
	return p.res, nil
}

// readQueue reads the queue's jobs that have used time or reserve some.
func (r *Reconciler) readQueue(ctx context.Context, now time.Time) (map[string]Accrual, error) {
	attr := r.o.Rule.attr()
	qads, err := r.o.Mirror.Query(ctx, TableJobs,
		"("+r.constraint()+") && (JobStatus == 2 || JobStatus == 6 || JobStatus == 7 || RemoteWallClockTime > 0 || "+
			"((JobStatus == 1 || JobStatus == 5) && AllowedExecuteDuration > 0 && "+iriJobConstraint+"))",
		append([]string{attr}, queueAttrs...), r.o.QueueLimit)
	if err != nil {
		return nil, fmt.Errorf("reading the queue: %w", err)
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
		reserved := r.o.Rule.Reserve(ad)
		if wall == 0 && reserved == 0 {
			// Held by the enforcer and never run: nothing to count.
			continue
		}
		queue[key] = Accrual{
			Key: key, Project: str(ad, attr), Owner: str(ad, "Owner"),
			NodeHours: node, CoreHours: core, JobHours: job, Reserved: reserved,
			GlobalJobID: gjid, ClusterID: cluster, ProcID: proc, Running: st == 2, AsOf: now,
			// Removed or completed: on its way to the history, where
			// the ledger may already have it.
			leaving: st == 3 || st == 4,
		}
	}
	return queue, nil
}

// followLog reads the history log from the checkpoint's position.
func (r *Reconciler) followLog(ctx context.Context, p *pass) error {
	var dedupe map[string]bool
	if p.cp.DedupeSince != 0 {
		var err error
		if dedupe, err = r.ledgerKeysSince(ctx, p.cp.DedupeSince); err != nil {
			return err
		}
	}
	for page := 1; ; page++ {
		lp, err := r.o.Log.Read(ctx, p.cp.Cursor, r.o.PageSize)
		if err != nil {
			return fmt.Errorf("reading the history log: %w", err)
		}
		if lp.Reset && len(p.cp.Cursor) > 0 {
			return r.fallbackNow(ctx, p, fmt.Sprintf("the history log no longer holds the position after %s (EnteredHistoryTime %d): rotated, truncated, or htcondordb restarted after a crash",
				p.cp.LastKey, p.cp.LastHistoryTime))
		}
		if len(lp.Records) == 0 {
			if lp.CaughtUp {
				p.cp.DedupeSince = 0
			}
			p.cp.LastPass = p.now
			return r.writePage(ctx, p, nil)
		}
		puts := map[string]string{}
		for _, rec := range lp.Records {
			p.res.HistoryRead++
			p.cp.Cursor = rec.Cursor
			key, _, _, _, ok := jobKey(rec.Ad)
			if ok {
				p.cp.LastKey = key
			}
			ht, _ := rec.Ad.EvaluateAttrInt(historyOrderAttr)
			p.cp.LastHistoryTime = ht
			p.cp.Watermark = max(p.cp.Watermark, ht)
			if !r.charged(rec.Ad) {
				continue
			}
			e, ok := r.entry(rec.Ad, p.now)
			if !ok {
				continue
			}
			p.seen[e.Key] = true
			if dedupe[e.Key] {
				continue
			}
			puts[e.Key] = encodeEntry(e)
		}
		caughtUp := lp.CaughtUp || len(lp.Records) < r.o.PageSize
		if caughtUp {
			p.cp.DedupeSince = 0
		}
		p.cp.LastPass = p.now
		if err := r.writePage(ctx, p, puts); err != nil {
			return err
		}
		if caughtUp {
			return nil
		}
		if page >= r.o.MaxPages {
			p.res.Behind = true
			r.log.Info("allocation reconciler: page limit reached; the next pass continues", "pages", page, "last", p.cp.LastKey)
			return nil
		}
	}
}

// writePage writes a page of ledger entries with the checkpoint, in one
// transaction.
func (r *Reconciler) writePage(ctx context.Context, p *pass, puts map[string]string) error {
	if puts == nil {
		puts = map[string]string{}
	}
	n := len(puts)
	cp := p.cp
	cp.Charged += int64(n)
	puts[checkpointKey] = encodeCheckpoint(cp)
	if err := r.o.Store.db.Write(ctx, LedgerTable, puts, nil); err != nil {
		return fmt.Errorf("writing %s: %w", LedgerTable, err)
	}
	p.cp = cp
	p.res.Charged += n
	return nil
}

// fallbackNow starts a time-ordered read and runs it.
func (r *Reconciler) fallbackNow(ctx context.Context, p *pass, why string) error {
	if err := r.startFallback(ctx, p, why); err != nil {
		return err
	}
	return r.fallback(ctx, p)
}

// startFallback records the log's end and where the time-ordered read
// starts.
func (r *Reconciler) startFallback(ctx context.Context, p *pass, why string) error {
	head, err := r.o.Log.Head(ctx)
	if err != nil {
		return fmt.Errorf("reading the history log's end: %w", err)
	}
	from := p.cp.Watermark - int64(r.o.FallbackWindow/time.Second)
	if from < 0 {
		from = 0
	}
	r.log.Warn("allocation reconciler: reading the history by time", "reason", why,
		"from", time.Unix(from, 0).UTC().Format(time.RFC3339))
	p.cp.FallbackHead, p.cp.FallbackFrom = head, from
	return r.writePage(ctx, p, nil)
}

// fallback reads the history by EnteredHistoryTime from FallbackFrom,
// charging jobs the ledger does not have, then moves to the log at
// FallbackHead.
func (r *Reconciler) fallback(ctx context.Context, p *pass) error {
	p.res.Fallback = true
	attr := r.o.Rule.attr()
	existing, err := r.ledgerKeysSince(ctx, p.cp.FallbackFrom)
	if err != nil {
		return err
	}
	cursor := p.cp.FallbackFrom
	for page := 1; ; page++ {
		ads, err := r.o.Mirror.Ascending(ctx, TableHistory,
			fmt.Sprintf("(%s) && %s >= %d", r.constraint(), historyOrderAttr, cursor),
			append([]string{attr}, historyAttrs...), historyOrderAttr, r.o.PageSize)
		if err != nil {
			return fmt.Errorf("reading the history: %w", err)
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
			if ads, err = r.o.Mirror.Query(ctx, TableHistory,
				fmt.Sprintf("(%s) && %s == %d", r.constraint(), historyOrderAttr, cursor),
				append([]string{attr}, historyAttrs...), 0); err != nil {
				return fmt.Errorf("reading the history: %w", err)
			}
			next = cursor + 1
		}
		puts := map[string]string{}
		for _, ad := range ads {
			p.res.HistoryRead++
			e, ok := r.entry(ad, p.now)
			if !ok {
				continue
			}
			p.seen[e.Key] = true
			p.cp.Watermark = max(p.cp.Watermark, e.HistoryTime)
			if existing[e.Key] {
				continue
			}
			existing[e.Key] = true
			puts[e.Key] = encodeEntry(e)
		}
		p.cp.LastPass = p.now
		if !full {
			// Done: follow the log from the end taken before the read.
			// What was added since is read again there, and skipped.
			p.cp.DedupeSince = p.cp.FallbackFrom
			p.cp.Cursor, p.cp.FallbackHead, p.cp.FallbackFrom = p.cp.FallbackHead, nil, 0
			p.cp.LastKey, p.cp.LastHistoryTime = "", 0
			return r.writePage(ctx, p, puts)
		}
		p.cp.FallbackFrom = next
		if err := r.writePage(ctx, p, puts); err != nil {
			return err
		}
		if page >= r.o.MaxPages {
			p.res.Behind = true
			return nil
		}
		cursor = next
	}
}

// refreshQueue rewrites the running table, and charges jobs that left the
// queue.
func (r *Reconciler) refreshQueue(ctx context.Context, p *pass, queue map[string]Accrual) error {
	prev, err := r.o.Store.Accruals(ctx, "")
	if err != nil {
		return err
	}
	// Jobs that finished but are still in the queue may already be in
	// the ledger; so may jobs remembered from the queue that are gone.
	var check []string
	for k, a := range queue {
		if a.leaving && !p.seen[k] {
			check = append(check, k)
		}
	}
	var missing []Accrual
	var deletes []string
	had := map[string]bool{}
	for _, a := range prev {
		had[a.Key] = true
		switch {
		case p.seen[a.Key]:
			deletes = append(deletes, a.Key)
		case queue[a.Key].Key != "":
		default:
			missing = append(missing, a)
			check = append(check, a.Key)
		}
	}
	inLedger, err := r.ledgerHas(ctx, check)
	if err != nil {
		return err
	}
	var lookup []Accrual
	for _, a := range missing {
		if inLedger[a.Key] {
			deletes = append(deletes, a.Key)
			continue
		}
		lookup = append(lookup, a)
	}
	found, err := r.lookupHistory(ctx, lookup)
	if err != nil {
		return err
	}
	puts := map[string]string{}
	ledger := map[string]string{}
	for _, a := range lookup {
		if ad, ok := found[a.Key]; ok {
			if e, ok := r.entry(ad, p.now); ok {
				ledger[e.Key] = encodeEntry(e)
			}
			deletes = append(deletes, a.Key)
			continue
		}
		if a.Departed.IsZero() {
			a.Departed = p.now
		}
		if p.now.Sub(a.Departed) >= r.o.DepartedTTL {
			ledger[a.Key] = encodeEntry(Entry{
				Key: a.Key, Kind: KindJob, Project: a.Project, Owner: a.Owner,
				NodeHours: a.NodeHours, CoreHours: a.CoreHours, JobHours: a.JobHours,
				ChargedAt: a.AsOf, GlobalJobID: a.GlobalJobID, ClusterID: a.ClusterID, ProcID: a.ProcID,
				RecordedAt: p.now, Source: "queue",
			})
			deletes = append(deletes, a.Key)
			p.res.FromSnapshot++
			continue
		}
		a.Running, a.Reserved = false, 0
		puts[a.Key] = encodeAccrual(a)
		p.res.Departed++
	}
	if len(ledger) > 0 {
		if err := r.writePage(ctx, p, ledger); err != nil {
			return err
		}
	}
	for key, a := range queue {
		if p.seen[key] || (a.leaving && inLedger[key]) {
			// In the history already: charged there.
			if had[key] && !p.seen[key] {
				deletes = append(deletes, key)
			}
			continue
		}
		puts[key] = encodeAccrual(a)
		p.res.Queue++
	}
	if err := r.o.Store.db.Write(ctx, RunningTable, puts, deletes); err != nil {
		return fmt.Errorf("writing %s: %w", RunningTable, err)
	}
	return nil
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

// ledgerKeysSince returns the keys of the job entries whose history
// record entered the history at or after from.
func (r *Reconciler) ledgerKeysSince(ctx context.Context, from int64) (map[string]bool, error) {
	return r.ledgerKeys(ctx, fmt.Sprintf("MyType == %s && Kind == %s && HistoryTime >= %d", quote(usageType), quote(KindJob), from))
}

// ledgerHas reports which of keys the ledger holds.
func (r *Reconciler) ledgerHas(ctx context.Context, keys []string) (map[string]bool, error) {
	out := map[string]bool{}
	const batch = 100
	for i := 0; i < len(keys); i += batch {
		var ors []string
		for _, k := range keys[i:min(i+batch, len(keys))] {
			ors = append(ors, "Id == "+quote(k))
		}
		got, err := r.ledgerKeys(ctx, fmt.Sprintf("MyType == %s && (%s)", quote(usageType), strings.Join(ors, " || ")))
		if err != nil {
			return nil, err
		}
		for k := range got {
			out[k] = true
		}
	}
	return out, nil
}

func (r *Reconciler) ledgerKeys(ctx context.Context, cons string) (map[string]bool, error) {
	rows, err := r.o.Store.db.Query(ctx, LedgerTable, cons, 0)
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
		start := r.o.Now()
		res, err := r.Pass(ctx)
		if r.o.Observe != nil && ctx.Err() == nil {
			r.o.Observe(res, err, r.o.Now().Sub(start))
		}
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			r.log.Warn("allocation reconciler pass failed; the next pass resumes from the checkpoint", "error", err)
		} else {
			r.log.Info("allocation reconciler pass", "history_read", res.HistoryRead, "charged", res.Charged,
				"queue", res.Queue, "departed", res.Departed, "behind", res.Behind, "fallback", res.Fallback)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
