// Package allocation keeps project allocations, and the usage charged
// against them, in htcondordb tables that the server's identity owns:
//
//   - iri_allocations: one ad per allocation (project, capability, amount,
//     unit, validity window).
//   - iri_allocation_changes: one ad per change to an allocation, and per
//     usage adjustment: who, when, what, why.
//   - iri_usage_ledger: one ad per finished job (keyed by the job's
//     GlobalJobId, so a job is charged once) and per manual adjustment,
//     plus the reconciler's checkpoint.
//   - iri_usage_running: one ad per job still in the queue that has used
//     time (running, or run before) or that reserves time (an API job idle or held
//     with a declared duration), rewritten on every reconciler pass.
//
// The Reconciler folds the schedd's history (from the htcondordb mirror)
// into the ledger and refreshes the running table; the account source and
// the submit policy read the tables.
//
// Accounting rules: usage is in node-hours. A job's wall time is
// RemoteWallClockTime, plus the current run for a running job. With
// CoresPerNode set, node-hours are wall time x RequestCpus / 3600 /
// CoresPerNode; otherwise wall time / 3600, each job counting as one node.
// Task jobs (IriTask = true) and jobs without the project attribute are not
// charged. Project names compare without regard to case, as ClassAd string
// comparison does.
package allocation

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/google/uuid"
)

// Table names in htcondordb.
const (
	AllocationsTable = "iri_allocations"
	ChangesTable     = "iri_allocation_changes"
	LedgerTable      = "iri_usage_ledger"
	RunningTable     = "iri_usage_running"
)

// Tables lists every table the package writes.
var Tables = []string{AllocationsTable, ChangesTable, LedgerTable, RunningTable}

// UnitNodeHours is the compute allocation unit.
const UnitNodeHours = "urn:doe-iri:allocation:compute:node-hours"

// CapabilityCompute is the one capability allocations draw on.
const CapabilityCompute = "compute"

// Ad types of the stored ads.
const (
	allocationType = "IriAllocation"
	changeType     = "IriAllocationChange"
	usageType      = "IriUsage"
	checkpointType = "IriUsageCheckpoint"
	runningType    = "IriRunningUsage"

	checkpointKey = "checkpoint"
)

// Ledger entry kinds.
const (
	KindJob        = "job"
	KindAdjustment = "adjustment"
)

// Change actions.
const (
	ActionCreate = "create"
	ActionSet    = "set"
	ActionAdjust = "adjust"
	ActionExpire = "expire"
	ActionDelete = "delete"
	ActionImport = "import"
)

// maxRows bounds a read of the allocations or changes tables.
const maxRows = 100000

// DB is the part of htcondordb the package uses. store.Mirror and
// *store.Memory implement it.
type DB interface {
	// Query returns the ads (ClassAd text) of table matching constraint,
	// at most limit of them (0: no limit). A table that does not exist
	// yet has no rows.
	Query(ctx context.Context, table, constraint string, limit int) ([]string, error)
	// Write stores puts and removes deletes in one transaction on table.
	Write(ctx context.Context, table string, puts map[string]string, deletes []string) error
	// Sum counts the ads of table matching constraint and sums attrs
	// over them.
	Sum(ctx context.Context, table, constraint string, attrs []string) ([]float64, int, error)
}

// Allocation is a project's allocation on one capability.
type Allocation struct {
	ID           string     `json:"id"`
	Project      string     `json:"project"`
	Capability   string     `json:"capability"`
	Amount       float64    `json:"amount"`
	Unit         string     `json:"unit"`
	ValidFrom    time.Time  `json:"valid_from"`
	ValidUntil   *time.Time `json:"valid_until,omitempty"`
	Deleted      bool       `json:"deleted,omitempty"`
	Created      time.Time  `json:"created"`
	LastModified time.Time  `json:"last_modified"`
	Note         string     `json:"note,omitempty"`
}

// ActiveAt reports whether a is in force at t: not deleted, and t within
// [ValidFrom, ValidUntil).
func (a Allocation) ActiveAt(t time.Time) bool {
	if a.Deleted || t.Before(a.ValidFrom) {
		return false
	}
	return a.ValidUntil == nil || t.Before(*a.ValidUntil)
}

// until is the end of a's window, or far in the future.
func (a Allocation) until() time.Time {
	if a.ValidUntil == nil {
		return time.Unix(math.MaxInt32*4, 0).UTC()
	}
	return *a.ValidUntil
}

func (a Allocation) overlaps(b Allocation) bool {
	return a.ValidFrom.Before(b.until()) && b.ValidFrom.Before(a.until())
}

// Change records one change to an allocation, or one usage adjustment.
type Change struct {
	ID           string    `json:"id"`
	AllocationID string    `json:"allocation_id,omitempty"`
	Project      string    `json:"project"`
	Action       string    `json:"action"`
	Actor        string    `json:"actor"`
	Reason       string    `json:"reason,omitempty"`
	Time         time.Time `json:"time"`
	// Detail says what changed, for people.
	Detail string `json:"detail"`
	// Amount is the allocation's amount after the change, OldAmount
	// before it; Delta the node-hours an adjustment charged (positive) or
	// credited (negative).
	Amount    *float64 `json:"amount,omitempty"`
	OldAmount *float64 `json:"old_amount,omitempty"`
	Delta     *float64 `json:"delta,omitempty"`
}

// Entry is one ledger entry: a finished job, or an adjustment.
type Entry struct {
	Key       string    `json:"key"`
	Kind      string    `json:"kind"`
	Project   string    `json:"project"`
	Owner     string    `json:"owner,omitempty"`
	NodeHours float64   `json:"node_hours"`
	CoreHours float64   `json:"core_hours"`
	JobHours  float64   `json:"job_hours"`
	ChargedAt time.Time `json:"charged_at"`
	// HistoryTime is the job's EnteredHistoryTime (0 for an adjustment,
	// or a job charged from its last queue snapshot).
	HistoryTime int64     `json:"history_time,omitempty"`
	GlobalJobID string    `json:"global_job_id,omitempty"`
	ClusterID   int64     `json:"cluster_id,omitempty"`
	ProcID      int64     `json:"proc_id,omitempty"`
	RecordedAt  time.Time `json:"recorded_at"`
	// Source is "history" for a job read from the history, "queue" for a
	// job charged from its last queue snapshot because it never appeared
	// in the history, "" for an adjustment.
	Source string `json:"source,omitempty"`
	Actor  string `json:"actor,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// Accrual is the usage so far of one job still in the queue (or one that
// has left the queue and is not in the history yet: Departed), and what
// it reserves.
type Accrual struct {
	Key       string  `json:"key"`
	Project   string  `json:"project"`
	Owner     string  `json:"owner"`
	NodeHours float64 `json:"node_hours"`
	CoreHours float64 `json:"core_hours"`
	JobHours  float64 `json:"job_hours"`
	// Reserved is the node-hours an idle or held job declares it may use
	// (its duration at its size), not yet used.
	Reserved    float64   `json:"reserved,omitempty"`
	GlobalJobID string    `json:"global_job_id"`
	ClusterID   int64     `json:"cluster_id"`
	ProcID      int64     `json:"proc_id"`
	Running     bool      `json:"running"`
	Departed    time.Time `json:"departed,omitzero"`
	AsOf        time.Time `json:"as_of"`

	leaving bool
}

// Checkpoint is the reconciler's progress through the history.
type Checkpoint struct {
	// Cursor is the position in htcondordb's history log (the order
	// records were added) just after the last record read; LastKey and
	// LastHistoryTime name that record.
	Cursor          []byte `json:"cursor,omitempty"`
	LastKey         string `json:"last_key,omitempty"`
	LastHistoryTime int64  `json:"last_history_time,omitempty"`
	// Watermark is the newest EnteredHistoryTime read.
	Watermark int64 `json:"watermark"`
	// FallbackFrom, when FallbackHead is set, is how far a time-ordered
	// read of the history has got after the log lost the cursor; the
	// log resumes at FallbackHead once it is done. DedupeSince marks the
	// log pages after a fallback that may repeat what it read.
	FallbackFrom int64     `json:"fallback_from,omitempty"`
	FallbackHead []byte    `json:"fallback_head,omitempty"`
	DedupeSince  int64     `json:"dedupe_since,omitempty"`
	LastPass     time.Time `json:"last_pass,omitzero"`
	// Charged counts the jobs the reconciler has charged, over all passes.
	Charged int64 `json:"charged"`
}

// Usage is what was used under one allocation (or by one user in it).
type Usage struct {
	// Charged is finished jobs and adjustments, in node-hours.
	NodeHours float64 `json:"node_hours"`
	CoreHours float64 `json:"core_hours"`
	JobHours  float64 `json:"job_hours"`
	Jobs      int     `json:"jobs"`
	// Adjustments are the node-hours adjustments added (included in
	// NodeHours).
	Adjustments float64 `json:"adjustments"`
	// Running is the usage so far of jobs in the queue (included in
	// NodeHours, CoreHours and JobHours).
	RunningNodeHours float64 `json:"running_node_hours"`
	RunningJobs      int     `json:"running_jobs"`
	// Reserved is what idle and held jobs declare they may still use
	// (not included in NodeHours).
	Reserved     float64 `json:"reserved"`
	ReservedJobs int     `json:"reserved_jobs"`
}

// Committed is what counts against the allocation: usage plus
// reservations.
func (u Usage) Committed() float64 { return u.NodeHours + u.Reserved }

// Store reads and writes the tables.
type Store struct {
	db DB
	// Namespace scopes derived allocation ids (the facility id).
	Namespace string
	// Seed holds the configured allocations (IRI_ACCOUNT_ALLOCATIONS),
	// in node-hours by project. Import writes them; a project read before
	// that gets its seed amount rather than the default.
	Seed map[string]float64
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// NewStore returns a Store over db.
func NewStore(db DB, namespace string) *Store { return &Store{db: db, Namespace: namespace} }

func (s *Store) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC().Truncate(time.Second)
	}
	return time.Now().UTC().Truncate(time.Second)
}

// ErrNotFound is returned for an id that names no allocation.
var ErrNotFound = errors.New("not found")

// DerivedID is the id of the allocation imported from configuration for
// project: the id the configured allocation always had.
func DerivedID(namespace, project string) string {
	name := "htcondor-iri/" + namespace + "/allocation/" + project + "/" + CapabilityCompute
	return uuid.NewSHA1(uuid.NameSpaceURL, []byte(name)).String()
}

// changeID is a new change record id. Version 7 ids order by creation,
// so changes made within one second sort in the order they were made.
func changeID() string {
	if id, err := uuid.NewV7(); err == nil {
		return id.String()
	}
	return uuid.NewString()
}

// ---- allocations ----

// List returns the allocations, oldest first; deleted ones only with
// withDeleted. project, if not "", selects one project.
func (s *Store) List(ctx context.Context, project string, withDeleted bool) ([]Allocation, error) {
	cons := "MyType == " + quote(allocationType)
	if project != "" {
		cons += " && Project == " + quote(project)
	}
	if !withDeleted {
		cons += " && Deleted =!= true"
	}
	rows, err := s.db.Query(ctx, AllocationsTable, cons, maxRows)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", AllocationsTable, err)
	}
	out := make([]Allocation, 0, len(rows))
	for _, r := range rows {
		a, err := decodeAllocation(r)
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", AllocationsTable, err)
		}
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].ValidFrom.Equal(out[j].ValidFrom) {
			return out[i].ValidFrom.Before(out[j].ValidFrom)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// Get returns one allocation, deleted or not.
func (s *Store) Get(ctx context.Context, id string) (Allocation, error) {
	rows, err := s.db.Query(ctx, AllocationsTable, "MyType == "+quote(allocationType)+" && Id == "+quote(id), 1)
	if err != nil {
		return Allocation{}, fmt.Errorf("reading %s: %w", AllocationsTable, err)
	}
	if len(rows) == 0 {
		return Allocation{}, fmt.Errorf("allocation %s: %w", id, ErrNotFound)
	}
	return decodeAllocation(rows[0])
}

// Active returns project's allocation in force at t, if any.
func (s *Store) Active(ctx context.Context, project string, t time.Time) (Allocation, bool, error) {
	list, err := s.List(ctx, project, false)
	if err != nil {
		return Allocation{}, false, err
	}
	for _, a := range list {
		if a.Capability == CapabilityCompute && a.ActiveAt(t) {
			return a, true, nil
		}
	}
	return Allocation{}, false, nil
}

func (a Allocation) validate() error {
	var errs []string
	if a.ID == "" {
		errs = append(errs, "no id")
	}
	if a.Project == "" {
		errs = append(errs, "no project")
	}
	if a.Capability != CapabilityCompute {
		errs = append(errs, fmt.Sprintf("capability %q is not %s", a.Capability, CapabilityCompute))
	}
	if a.Unit != UnitNodeHours {
		errs = append(errs, fmt.Sprintf("unit %q is not %s", a.Unit, UnitNodeHours))
	}
	if a.Amount < 0 || math.IsNaN(a.Amount) || math.IsInf(a.Amount, 0) {
		errs = append(errs, "amount must be a non-negative number")
	}
	if a.ValidFrom.IsZero() {
		errs = append(errs, "no start of the validity window")
	}
	if a.ValidUntil != nil && !a.ValidUntil.After(a.ValidFrom) {
		errs = append(errs, "the validity window ends before it starts")
	}
	if len(errs) > 0 {
		return fmt.Errorf("invalid allocation: %s", strings.Join(errs, "; "))
	}
	return nil
}

// checkOverlap refuses a, a new or changed allocation, whose window
// overlaps another of the project's allocations on the same capability.
func (s *Store) checkOverlap(ctx context.Context, a Allocation) error {
	if a.Deleted {
		return nil
	}
	list, err := s.List(ctx, a.Project, false)
	if err != nil {
		return err
	}
	for _, o := range list {
		if o.ID != a.ID && o.Capability == a.Capability && o.overlaps(a) {
			return fmt.Errorf("project %s already has allocation %s for %s; allocations of one project may not overlap (expire it first, or give this one a later -from)", a.Project, o.ID, window(o))
		}
	}
	return nil
}

func window(a Allocation) string {
	if a.ValidUntil == nil {
		return a.ValidFrom.Format(time.RFC3339) + " onward"
	}
	return a.ValidFrom.Format(time.RFC3339) + " to " + a.ValidUntil.Format(time.RFC3339)
}

// put stores a and its change record.
func (s *Store) put(ctx context.Context, a Allocation, c Change) error {
	if err := s.db.Write(ctx, AllocationsTable, map[string]string{a.ID: encodeAllocation(a)}, nil); err != nil {
		return err
	}
	if err := s.db.Write(ctx, ChangesTable, map[string]string{c.ID: encodeChange(c)}, nil); err != nil {
		return fmt.Errorf("allocation %s stored, but its change record was not: %w", a.ID, err)
	}
	return nil
}

// Create stores a new allocation. An empty ID is filled in; Created and
// LastModified are set.
func (s *Store) Create(ctx context.Context, a Allocation, actor, reason string) (Allocation, error) {
	now := s.now()
	if a.ID == "" {
		a.ID = uuid.NewString()
	}
	if a.Capability == "" {
		a.Capability = CapabilityCompute
	}
	if a.Unit == "" {
		a.Unit = UnitNodeHours
	}
	if a.ValidFrom.IsZero() {
		a.ValidFrom = now
	}
	a.Created, a.LastModified = now, now
	if err := a.validate(); err != nil {
		return Allocation{}, err
	}
	if _, err := s.Get(ctx, a.ID); err == nil {
		return Allocation{}, fmt.Errorf("allocation %s already exists", a.ID)
	} else if !errors.Is(err, ErrNotFound) {
		return Allocation{}, err
	}
	if err := s.checkOverlap(ctx, a); err != nil {
		return Allocation{}, err
	}
	amt := a.Amount
	c := Change{
		ID: changeID(), AllocationID: a.ID, Project: a.Project, Action: ActionCreate,
		Actor: actor, Reason: reason, Time: now, Amount: &amt,
		Detail: fmt.Sprintf("created: %s node-hours, %s", fmtHours(a.Amount), window(a)),
	}
	return a, s.put(ctx, a, c)
}

// Update describes a change to an allocation; nil fields stay.
type Update struct {
	Amount     *float64
	ValidFrom  *time.Time
	ValidUntil *time.Time
	// ClearUntil makes the allocation open-ended.
	ClearUntil bool
	Note       *string
}

// Set applies u to allocation id.
func (s *Store) Set(ctx context.Context, id string, u Update, actor, reason string) (Allocation, error) {
	return s.change(ctx, id, ActionSet, actor, reason, func(a *Allocation) {
		if u.Amount != nil {
			a.Amount = *u.Amount
		}
		if u.ValidFrom != nil {
			a.ValidFrom = *u.ValidFrom
		}
		if u.ValidUntil != nil {
			t := *u.ValidUntil
			a.ValidUntil = &t
		}
		if u.ClearUntil {
			a.ValidUntil = nil
		}
		if u.Note != nil {
			a.Note = *u.Note
		}
	})
}

// Expire ends allocation id's window at t (if it ends later or never).
func (s *Store) Expire(ctx context.Context, id string, t time.Time, actor, reason string) (Allocation, error) {
	return s.change(ctx, id, ActionExpire, actor, reason, func(a *Allocation) {
		if t.Before(a.ValidFrom) {
			t = a.ValidFrom.Add(time.Second)
		}
		if a.ValidUntil == nil || t.Before(*a.ValidUntil) {
			a.ValidUntil = &t
		}
	})
}

// Delete marks allocation id deleted. The ad and its change records stay.
func (s *Store) Delete(ctx context.Context, id, actor, reason string) (Allocation, error) {
	return s.change(ctx, id, ActionDelete, actor, reason, func(a *Allocation) { a.Deleted = true })
}

func (s *Store) change(ctx context.Context, id, action, actor, reason string, apply func(*Allocation)) (Allocation, error) {
	a, err := s.Get(ctx, id)
	if err != nil {
		return Allocation{}, err
	}
	if a.Deleted {
		return Allocation{}, fmt.Errorf("allocation %s is deleted", id)
	}
	old := a
	apply(&a)
	a.LastModified = s.now()
	if err := a.validate(); err != nil {
		return Allocation{}, err
	}
	if err := s.checkOverlap(ctx, a); err != nil {
		return Allocation{}, err
	}
	amt, oldAmt := a.Amount, old.Amount
	c := Change{
		ID: changeID(), AllocationID: a.ID, Project: a.Project, Action: action,
		Actor: actor, Reason: reason, Time: a.LastModified, Amount: &amt, OldAmount: &oldAmt,
		Detail: describe(old, a),
	}
	return a, s.put(ctx, a, c)
}

func describe(old, a Allocation) string {
	var parts []string
	if old.Amount != a.Amount {
		parts = append(parts, fmt.Sprintf("amount %s -> %s node-hours", fmtHours(old.Amount), fmtHours(a.Amount)))
	}
	if !old.ValidFrom.Equal(a.ValidFrom) || !equalTime(old.ValidUntil, a.ValidUntil) {
		parts = append(parts, fmt.Sprintf("window %s -> %s", window(old), window(a)))
	}
	if old.Note != a.Note {
		parts = append(parts, fmt.Sprintf("note %q -> %q", old.Note, a.Note))
	}
	if !old.Deleted && a.Deleted {
		parts = append(parts, "deleted")
	}
	if len(parts) == 0 {
		return "no change"
	}
	return strings.Join(parts, "; ")
}

func equalTime(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(*b)
}

// Import creates an allocation with the derived id for each project of
// amounts (node-hours) that has never had one with that id: a project
// whose imported allocation was changed or deleted is left alone. It
// returns the projects it created allocations for.
func (s *Store) Import(ctx context.Context, amounts map[string]float64, actor, reason string) ([]string, error) {
	var created []string
	for _, p := range sortedKeys(amounts) {
		id := DerivedID(s.Namespace, p)
		if _, err := s.Get(ctx, id); err == nil {
			continue
		} else if !errors.Is(err, ErrNotFound) {
			return created, err
		}
		a := Allocation{ID: id, Project: p, Amount: amounts[p], ValidFrom: time.Unix(0, 0).UTC()}
		if err := s.importOne(ctx, a, actor, reason); err != nil {
			return created, fmt.Errorf("project %s: %w", p, err)
		}
		created = append(created, p)
	}
	return created, nil
}

// EnsureDefault gives project an allocation of amount node-hours, with
// the derived id, if it has never had one with that id and has no
// allocation in force now. The change record's key is fixed, so two
// servers doing this at once write the same ads.
func (s *Store) EnsureDefault(ctx context.Context, project string, amount float64, actor string) (Allocation, bool, error) {
	return s.ensure(ctx, project, amount, actor, "IRI_ACCOUNT_DEFAULT_ALLOCATION")
}

func (s *Store) ensure(ctx context.Context, project string, amount float64, actor, reason string) (Allocation, bool, error) {
	id := DerivedID(s.Namespace, project)
	if a, err := s.Get(ctx, id); err == nil {
		return a, a.ActiveAt(s.now()), nil
	} else if !errors.Is(err, ErrNotFound) {
		return Allocation{}, false, err
	}
	if a, ok, err := s.Active(ctx, project, s.now()); err != nil || ok {
		return a, ok, err
	}
	a := Allocation{ID: id, Project: project, Amount: amount, ValidFrom: time.Unix(0, 0).UTC()}
	if err := s.importOne(ctx, a, actor, reason); err != nil {
		return Allocation{}, false, err
	}
	a, err := s.Get(ctx, id)
	return a, err == nil, err
}

func (s *Store) importOne(ctx context.Context, a Allocation, actor, reason string) error {
	now := s.now()
	a.Capability, a.Unit, a.Created, a.LastModified = CapabilityCompute, UnitNodeHours, now, now
	if err := a.validate(); err != nil {
		return err
	}
	if err := s.checkOverlap(ctx, a); err != nil {
		return err
	}
	amt := a.Amount
	c := Change{
		ID: "import:" + a.ID, AllocationID: a.ID, Project: a.Project, Action: ActionImport,
		Actor: actor, Reason: reason, Time: now, Amount: &amt,
		Detail: fmt.Sprintf("imported from configuration: %s node-hours", fmtHours(a.Amount)),
	}
	return s.put(ctx, a, c)
}

// Changes returns the change records, oldest first: of one allocation
// (allocationID), of one project, or all ("" for both).
func (s *Store) Changes(ctx context.Context, project, allocationID string) ([]Change, error) {
	cons := "MyType == " + quote(changeType)
	if project != "" {
		cons += " && Project == " + quote(project)
	}
	if allocationID != "" {
		cons += " && AllocationId == " + quote(allocationID)
	}
	rows, err := s.db.Query(ctx, ChangesTable, cons, maxRows)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", ChangesTable, err)
	}
	out := make([]Change, 0, len(rows))
	for _, r := range rows {
		c, err := decodeChange(r)
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", ChangesTable, err)
		}
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Time.Equal(out[j].Time) {
			return out[i].Time.Before(out[j].Time)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// ---- adjustments and usage ----

// Adjust charges project nodeHours (negative: a credit) at the current
// time, with a reason, and records the change.
func (s *Store) Adjust(ctx context.Context, project string, nodeHours float64, actor, reason string) (Entry, error) {
	if project == "" || nodeHours == 0 || math.IsNaN(nodeHours) || math.IsInf(nodeHours, 0) {
		return Entry{}, errors.New("an adjustment needs a project and a non-zero number of node-hours")
	}
	if strings.TrimSpace(reason) == "" {
		return Entry{}, errors.New("an adjustment needs a reason")
	}
	now := s.now()
	e := Entry{
		Key: "adj:" + uuid.NewString(), Kind: KindAdjustment, Project: project, NodeHours: nodeHours,
		ChargedAt: now, RecordedAt: now, Actor: actor, Reason: reason,
	}
	if err := s.db.Write(ctx, LedgerTable, map[string]string{e.Key: encodeEntry(e)}, nil); err != nil {
		return Entry{}, err
	}
	allocID := ""
	if a, ok, err := s.Active(ctx, project, now); err == nil && ok {
		allocID = a.ID
	}
	verb := "debit"
	if nodeHours < 0 {
		verb = "credit"
	}
	d := nodeHours
	c := Change{
		ID: changeID(), AllocationID: allocID, Project: project, Action: ActionAdjust,
		Actor: actor, Reason: reason, Time: now, Delta: &d,
		Detail: fmt.Sprintf("%s of %s node-hours (ledger entry %s)", verb, fmtHours(math.Abs(nodeHours)), e.Key),
	}
	if err := s.db.Write(ctx, ChangesTable, map[string]string{c.ID: encodeChange(c)}, nil); err != nil {
		return e, fmt.Errorf("adjustment %s stored, but its change record was not: %w", e.Key, err)
	}
	return e, nil
}

// Usage sums what project used between from and until: ledger entries
// charged in that window, plus the queue's jobs when now is in it. With
// owner set, only that user's jobs (adjustments belong to no user).
func (s *Store) Usage(ctx context.Context, project, owner string, from, until, now time.Time) (Usage, error) {
	cons := fmt.Sprintf("MyType == %s && Project == %s && ChargedAt >= %d && ChargedAt < %d",
		quote(usageType), quote(project), from.Unix(), until.Unix())
	if owner != "" {
		cons += " && Owner == " + quote(owner)
	}
	attrs := []string{"NodeHours", "CoreHours", "JobHours"}
	var u Usage
	jobs, n, err := s.db.Sum(ctx, LedgerTable, cons+" && Kind == "+quote(KindJob), attrs)
	if err != nil {
		return Usage{}, fmt.Errorf("reading %s: %w", LedgerTable, err)
	}
	u.NodeHours, u.CoreHours, u.JobHours, u.Jobs = jobs[0], jobs[1], jobs[2], n
	if owner == "" {
		adj, _, err := s.db.Sum(ctx, LedgerTable, cons+" && Kind == "+quote(KindAdjustment), attrs[:1])
		if err != nil {
			return Usage{}, fmt.Errorf("reading %s: %w", LedgerTable, err)
		}
		u.Adjustments = adj[0]
		u.NodeHours += adj[0]
	}
	if !now.Before(from) && now.Before(until) {
		rcons := "MyType == " + quote(runningType) + " && Project == " + quote(project)
		if owner != "" {
			rcons += " && Owner == " + quote(owner)
		}
		run, _, err := s.db.Sum(ctx, RunningTable, rcons, []string{"NodeHours", "CoreHours", "JobHours", "Reserved", "Accruing", "Reserving"})
		if err != nil {
			return Usage{}, fmt.Errorf("reading %s: %w", RunningTable, err)
		}
		u.RunningNodeHours, u.RunningJobs = run[0], int(run[4])
		u.NodeHours += run[0]
		u.CoreHours += run[1]
		u.JobHours += run[2]
		u.Reserved, u.ReservedJobs = run[3], int(run[5])
	}
	return u, nil
}

// AllocationUsage is Usage over a's window.
func (s *Store) AllocationUsage(ctx context.Context, a Allocation, owner string) (Usage, error) {
	return s.Usage(ctx, a.Project, owner, a.ValidFrom, a.until(), s.now())
}

// Entries returns ledger entries of project (all projects if ""), newest
// charge first, at most limit.
func (s *Store) Entries(ctx context.Context, project string, limit int) ([]Entry, error) {
	cons := "MyType == " + quote(usageType)
	if project != "" {
		cons += " && Project == " + quote(project)
	}
	rows, err := s.db.Query(ctx, LedgerTable, cons, 0)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", LedgerTable, err)
	}
	out := make([]Entry, 0, len(rows))
	for _, r := range rows {
		e, err := decodeEntry(r)
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", LedgerTable, err)
		}
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].ChargedAt.Equal(out[j].ChargedAt) {
			return out[i].ChargedAt.After(out[j].ChargedAt)
		}
		return out[i].Key < out[j].Key
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// Accruals returns the running table's rows, of project if not "".
func (s *Store) Accruals(ctx context.Context, project string) ([]Accrual, error) {
	cons := "MyType == " + quote(runningType)
	if project != "" {
		cons += " && Project == " + quote(project)
	}
	rows, err := s.db.Query(ctx, RunningTable, cons, 0)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", RunningTable, err)
	}
	out := make([]Accrual, 0, len(rows))
	for _, r := range rows {
		a, err := decodeAccrual(r)
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", RunningTable, err)
		}
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

// Checkpoint returns the reconciler's checkpoint (zero before the first
// pass).
func (s *Store) Checkpoint(ctx context.Context) (Checkpoint, error) {
	rows, err := s.db.Query(ctx, LedgerTable, "MyType == "+quote(checkpointType), 1)
	if err != nil {
		return Checkpoint{}, fmt.Errorf("reading %s: %w", LedgerTable, err)
	}
	if len(rows) == 0 {
		return Checkpoint{}, nil
	}
	ad, err := parseAd(rows[0])
	if err != nil {
		return Checkpoint{}, err
	}
	cp := Checkpoint{
		Cursor: b64(ad, "Cursor"), LastKey: str(ad, "LastKey"), FallbackHead: b64(ad, "FallbackHead"),
		LastPass: unix(ad, "LastPass"),
	}
	cp.LastHistoryTime, _ = ad.EvaluateAttrInt("LastHistoryTime")
	cp.Watermark, _ = ad.EvaluateAttrInt("Watermark")
	cp.FallbackFrom, _ = ad.EvaluateAttrInt("FallbackFrom")
	cp.DedupeSince, _ = ad.EvaluateAttrInt("DedupeSince")
	cp.Charged, _ = ad.EvaluateAttrInt("Charged")
	return cp, nil
}

// ---- ClassAd encoding ----

// encodeAllocation writes the capability as CapabilityName: Capability is
// one of HTCondor's private attributes, which ClassAd text and htcondordb
// reads leave out.
func encodeAllocation(a Allocation) string {
	ad := classad.New()
	ad.InsertAttrString("MyType", allocationType)
	ad.InsertAttrString("Id", a.ID)
	ad.InsertAttrString("Project", a.Project)
	ad.InsertAttrString("CapabilityName", a.Capability)
	ad.InsertAttrFloat("Amount", a.Amount)
	ad.InsertAttrString("Unit", a.Unit)
	ad.InsertAttr("ValidFrom", a.ValidFrom.Unix())
	if a.ValidUntil != nil {
		ad.InsertAttr("ValidUntil", a.ValidUntil.Unix())
	}
	ad.InsertAttrBool("Deleted", a.Deleted)
	ad.InsertAttr("Created", a.Created.Unix())
	ad.InsertAttr("LastModified", a.LastModified.Unix())
	if a.Note != "" {
		ad.InsertAttrString("Note", a.Note)
	}
	return ad.MarshalOld()
}

func decodeAllocation(text string) (Allocation, error) {
	ad, err := parseAd(text)
	if err != nil {
		return Allocation{}, err
	}
	a := Allocation{
		ID: str(ad, "Id"), Project: str(ad, "Project"), Capability: str(ad, "CapabilityName"),
		Unit: str(ad, "Unit"), ValidFrom: unix(ad, "ValidFrom"), Created: unix(ad, "Created"),
		LastModified: unix(ad, "LastModified"), Note: str(ad, "Note"),
	}
	a.Amount, _ = ad.EvaluateAttrNumber("Amount")
	a.Deleted, _ = ad.EvaluateAttrBool("Deleted")
	if _, ok := ad.EvaluateAttrInt("ValidUntil"); ok {
		t := unix(ad, "ValidUntil")
		a.ValidUntil = &t
	}
	if a.ID == "" {
		return Allocation{}, errors.New("an allocation ad without an Id")
	}
	return a, nil
}

func encodeChange(c Change) string {
	ad := classad.New()
	ad.InsertAttrString("MyType", changeType)
	ad.InsertAttrString("Id", c.ID)
	if c.AllocationID != "" {
		ad.InsertAttrString("AllocationId", c.AllocationID)
	}
	ad.InsertAttrString("Project", c.Project)
	ad.InsertAttrString("Action", c.Action)
	ad.InsertAttrString("Actor", c.Actor)
	if c.Reason != "" {
		ad.InsertAttrString("Reason", c.Reason)
	}
	ad.InsertAttr("Time", c.Time.Unix())
	ad.InsertAttrString("Detail", c.Detail)
	for name, v := range map[string]*float64{"Amount": c.Amount, "OldAmount": c.OldAmount, "Delta": c.Delta} {
		if v != nil {
			ad.InsertAttrFloat(name, *v)
		}
	}
	return ad.MarshalOld()
}

func decodeChange(text string) (Change, error) {
	ad, err := parseAd(text)
	if err != nil {
		return Change{}, err
	}
	c := Change{
		ID: str(ad, "Id"), AllocationID: str(ad, "AllocationId"), Project: str(ad, "Project"),
		Action: str(ad, "Action"), Actor: str(ad, "Actor"), Reason: str(ad, "Reason"),
		Time: unix(ad, "Time"), Detail: str(ad, "Detail"),
	}
	num := func(name string) *float64 {
		if v, ok := ad.EvaluateAttrNumber(name); ok {
			return &v
		}
		return nil
	}
	c.Amount, c.OldAmount, c.Delta = num("Amount"), num("OldAmount"), num("Delta")
	return c, nil
}

func encodeEntry(e Entry) string {
	ad := classad.New()
	ad.InsertAttrString("MyType", usageType)
	ad.InsertAttrString("Id", e.Key)
	ad.InsertAttrString("Kind", e.Kind)
	ad.InsertAttrString("Project", e.Project)
	if e.Owner != "" {
		ad.InsertAttrString("Owner", e.Owner)
	}
	ad.InsertAttrFloat("NodeHours", e.NodeHours)
	ad.InsertAttrFloat("CoreHours", e.CoreHours)
	ad.InsertAttrFloat("JobHours", e.JobHours)
	ad.InsertAttr("ChargedAt", e.ChargedAt.Unix())
	if e.HistoryTime != 0 {
		ad.InsertAttr("HistoryTime", e.HistoryTime)
	}
	if e.GlobalJobID != "" {
		ad.InsertAttrString("GlobalJobId", e.GlobalJobID)
		ad.InsertAttr("ClusterId", e.ClusterID)
		ad.InsertAttr("ProcId", e.ProcID)
	}
	ad.InsertAttr("RecordedAt", e.RecordedAt.Unix())
	for name, v := range map[string]string{"Source": e.Source, "Actor": e.Actor, "Reason": e.Reason} {
		if v != "" {
			ad.InsertAttrString(name, v)
		}
	}
	return ad.MarshalOld()
}

func decodeEntry(text string) (Entry, error) {
	ad, err := parseAd(text)
	if err != nil {
		return Entry{}, err
	}
	e := Entry{
		Key: str(ad, "Id"), Kind: str(ad, "Kind"), Project: str(ad, "Project"), Owner: str(ad, "Owner"),
		ChargedAt: unix(ad, "ChargedAt"), GlobalJobID: str(ad, "GlobalJobId"), RecordedAt: unix(ad, "RecordedAt"),
		Source: str(ad, "Source"), Actor: str(ad, "Actor"), Reason: str(ad, "Reason"),
	}
	e.NodeHours, _ = ad.EvaluateAttrNumber("NodeHours")
	e.CoreHours, _ = ad.EvaluateAttrNumber("CoreHours")
	e.JobHours, _ = ad.EvaluateAttrNumber("JobHours")
	e.HistoryTime, _ = ad.EvaluateAttrInt("HistoryTime")
	e.ClusterID, _ = ad.EvaluateAttrInt("ClusterId")
	e.ProcID, _ = ad.EvaluateAttrInt("ProcId")
	return e, nil
}

func encodeCheckpoint(c Checkpoint) string {
	ad := classad.New()
	ad.InsertAttrString("MyType", checkpointType)
	ad.InsertAttrString("Id", checkpointKey)
	if len(c.Cursor) > 0 {
		ad.InsertAttrString("Cursor", base64.StdEncoding.EncodeToString(c.Cursor))
	}
	if c.LastKey != "" {
		ad.InsertAttrString("LastKey", c.LastKey)
	}
	ad.InsertAttr("LastHistoryTime", c.LastHistoryTime)
	ad.InsertAttr("Watermark", c.Watermark)
	if len(c.FallbackHead) > 0 {
		ad.InsertAttrString("FallbackHead", base64.StdEncoding.EncodeToString(c.FallbackHead))
		ad.InsertAttr("FallbackFrom", c.FallbackFrom)
	}
	if c.DedupeSince != 0 {
		ad.InsertAttr("DedupeSince", c.DedupeSince)
	}
	ad.InsertAttr("LastPass", c.LastPass.Unix())
	ad.InsertAttr("Charged", c.Charged)
	return ad.MarshalOld()
}

func encodeAccrual(a Accrual) string {
	ad := classad.New()
	ad.InsertAttrString("MyType", runningType)
	ad.InsertAttrString("Id", a.Key)
	ad.InsertAttrString("Project", a.Project)
	ad.InsertAttrString("Owner", a.Owner)
	ad.InsertAttrFloat("NodeHours", a.NodeHours)
	ad.InsertAttrFloat("CoreHours", a.CoreHours)
	ad.InsertAttrFloat("JobHours", a.JobHours)
	ad.InsertAttrFloat("Reserved", a.Reserved)
	// Counted by htcondordb's sums: jobs with usage, jobs with a
	// reservation.
	ad.InsertAttr("Accruing", boolInt(a.NodeHours > 0 || a.JobHours > 0))
	ad.InsertAttr("Reserving", boolInt(a.Reserved > 0))
	ad.InsertAttrString("GlobalJobId", a.GlobalJobID)
	ad.InsertAttr("ClusterId", a.ClusterID)
	ad.InsertAttr("ProcId", a.ProcID)
	ad.InsertAttrBool("Running", a.Running)
	if !a.Departed.IsZero() {
		ad.InsertAttr("Departed", a.Departed.Unix())
	}
	ad.InsertAttr("AsOf", a.AsOf.Unix())
	return ad.MarshalOld()
}

func decodeAccrual(text string) (Accrual, error) {
	ad, err := parseAd(text)
	if err != nil {
		return Accrual{}, err
	}
	a := Accrual{
		Key: str(ad, "Id"), Project: str(ad, "Project"), Owner: str(ad, "Owner"),
		GlobalJobID: str(ad, "GlobalJobId"), AsOf: unix(ad, "AsOf"),
	}
	a.NodeHours, _ = ad.EvaluateAttrNumber("NodeHours")
	a.CoreHours, _ = ad.EvaluateAttrNumber("CoreHours")
	a.JobHours, _ = ad.EvaluateAttrNumber("JobHours")
	a.Reserved, _ = ad.EvaluateAttrNumber("Reserved")
	a.ClusterID, _ = ad.EvaluateAttrInt("ClusterId")
	a.ProcID, _ = ad.EvaluateAttrInt("ProcId")
	a.Running, _ = ad.EvaluateAttrBool("Running")
	if _, ok := ad.EvaluateAttrInt("Departed"); ok {
		a.Departed = unix(ad, "Departed")
	}
	if a.Key == "" {
		return Accrual{}, errors.New("a running-usage ad without an Id")
	}
	return a, nil
}

// parseAd reads an ad in either ClassAd syntax.
func parseAd(text string) (*classad.ClassAd, error) {
	if t := strings.TrimSpace(text); strings.HasPrefix(t, "[") {
		return classad.Parse(t)
	}
	return classad.ParseOld(text)
}

func str(ad *classad.ClassAd, attr string) string {
	v, _ := ad.EvaluateAttrString(attr)
	return v
}

func unix(ad *classad.ClassAd, attr string) time.Time {
	v, ok := ad.EvaluateAttrInt(attr)
	if !ok {
		return time.Time{}
	}
	return time.Unix(v, 0).UTC()
}

func quote(s string) string { return classad.Quote(s) }

func boolInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

func b64(ad *classad.ClassAd, attr string) []byte {
	v := str(ad, attr)
	if v == "" {
		return nil
	}
	b, err := base64.StdEncoding.DecodeString(v)
	if err != nil {
		return nil
	}
	return b
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// Round rounds node-hours for display: three decimals.
func Round(f float64) float64 { return math.Round(f*1000) / 1000 }

func fmtHours(f float64) string { return fmt.Sprintf("%g", Round(f)) }

// Accrual returns the running table's row for a job key, if any.
func (s *Store) Accrual(ctx context.Context, key string) (Accrual, bool, error) {
	rows, err := s.db.Query(ctx, RunningTable, "MyType == "+quote(runningType)+" && Id == "+quote(key), 1)
	if err != nil {
		return Accrual{}, false, fmt.Errorf("reading %s: %w", RunningTable, err)
	}
	if len(rows) == 0 {
		return Accrual{}, false, nil
	}
	a, err := decodeAccrual(rows[0])
	return a, err == nil, err
}
