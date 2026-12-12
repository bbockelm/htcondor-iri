package webui

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/htcondor/golang-htcondor/webapi/ownerscope"

	"github.com/bbockelm/htcondor-iri/backend/jobspec"
	"github.com/bbockelm/htcondor-iri/backend/tasks"
)

// Mirror reads the htcondordb mirror of the schedd's queue ("jobs") and
// history ("history") as the server's own account. apcompute.FromConn
// returns one.
type Mirror interface {
	Query(ctx context.Context, table, constraint string, attrs []string, limit int) ([]*classad.ClassAd, error)
}

// NewestMirror is a Mirror that can also return the k rows with the
// largest orderAttr, ordered by the mirror (htcondordb's TopK). The
// activity reads use it when more rows match than they take, so the rows
// kept are the newest.
type NewestMirror interface {
	Mirror
	Newest(ctx context.Context, table, constraint string, attrs []string, orderAttr string, k int) ([]*classad.ClassAd, error)
}

// Mirror tables.
const (
	tableJobs    = "jobs"
	tableHistory = "history"
)

// maxRows bounds the ads one activity read takes from each table. When
// more match, the newest are kept and the read is marked truncated.
const maxRows = 5000

// The attributes the newest rows are chosen by: submission for the queue,
// entry into the archive for history.
const (
	queueOrderAttr   = "QDate"
	historyOrderAttr = "EnteredHistoryTime"
)

// Row is one IRI job or filesystem task, as the activity pages show it.
type Row struct {
	Kind      string `json:"kind"` // "job" or "task"
	ID        string `json:"id"`
	Owner     string `json:"owner"`
	Name      string `json:"name,omitempty"`      // a job's name (JobBatchName)
	Operation string `json:"operation,omitempty"` // a task's operation
	Path      string `json:"path,omitempty"`      // a task's path argument
	Resource  string `json:"resource,omitempty"`  // the resource's configured name, else its id
	State     string `json:"state"`               // the IRI state
	Message   string `json:"message,omitempty"`
	ExitCode  *int   `json:"exit_code,omitempty"`
	// Result summarizes a finished task's result (its output, shortened).
	Result    string `json:"result,omitempty"`
	Submitted int64  `json:"submitted,omitempty"` // QDate
	Started   int64  `json:"started,omitempty"`   // JobStartDate
	Finished  int64  `json:"finished,omitempty"`  // CompletionDate, else when it left the queue
	Updated   int64  `json:"updated,omitempty"`   // EnteredCurrentStatus
	InQueue   bool   `json:"in_queue"`
	// Test: a test job submitted from the web interface.
	Test bool `json:"test,omitempty"`
}

// Failed reports whether the row ended badly or needs attention.
func (r Row) Failed() bool { return r.State == "failed" || r.State == "held" }

// rowAttrs is the projection of an activity read.
var rowAttrs = func() []string {
	set := append(slices.Clone(jobspec.StatusAttrs), tasks.Attrs()...)
	set = append(set, "JobBatchName", "JobStartDate", jobspec.AttrIriResource, "RoutedFromJobId", tasks.AttrTask,
		tasks.AttrDeleted, historyOrderAttr, "EnteredCurrentStatus", "CompletionDate", jobspec.AttrIriTestJob)
	slices.Sort(set)
	return slices.Compact(set)
}()

// activity reads IRI jobs and tasks from the mirror.
type activity struct {
	mirror    Mirror
	limit     int // rows per table; 0 means maxRows
	window    time.Duration
	now       func() time.Time
	resources map[string]string // resource id -> configured name
}

// errNoMirror: the deployment has no htcondordb to read activity from.
var errNoMirror = errors.New("no htcondordb mirror is configured")

// rows returns the IRI jobs and tasks owned by owner, newest first: those
// in the queue, and those that left it within the activity window. An
// empty owner means every user's; only the admin views pass it.
// truncated reports that a table had more matching rows than were read.
//
// The constraint selects the owner, and every ad is checked again here:
// the mirror is read as the server's own account, which sees all users'
// jobs, and ClassAd == compares strings without case.
func (a *activity) rows(ctx context.Context, owner string, all bool) (rows []Row, truncated bool, err error) {
	if a.mirror == nil {
		return nil, false, errNoMirror
	}
	if owner == "" && !all {
		return nil, false, errors.New("activity: no owner")
	}
	cons := fmt.Sprintf("(%s =?= true || %s =?= true) && RoutedFromJobId =?= undefined && %s =!= true",
		jobspec.AttrIriJob, tasks.AttrTask, tasks.AttrDeleted)
	if !all {
		cons = "Owner == " + ownerscope.StringLit(owner) + " && " + cons
	}
	// History by when each job left the queue: the archive's entry time,
	// or its last status change in a record without one.
	floor := a.floor()
	hcons := fmt.Sprintf("%s && ifThenElse(%s =!= undefined, %s, EnteredCurrentStatus) >= %d", cons, historyOrderAttr, historyOrderAttr, floor)

	ents, truncated, err := a.collect(ctx, cons, hcons, floor, func(r Row) bool { return all || r.Owner == owner })
	if err != nil {
		return nil, false, err
	}
	out := make([]Row, 0, len(ents))
	for _, e := range ents {
		out = append(out, e.row)
	}
	slices.SortFunc(out, func(x, y Row) int {
		return cmp.Or(cmp.Compare(y.Submitted, x.Submitted), cmp.Compare(y.ID, x.ID), cmp.Compare(x.Kind, y.Kind))
	})
	return out, truncated, nil
}

// floor is the start of the activity window, in Unix seconds.
func (a *activity) floor() int64 { return a.now().Add(-a.window).Unix() }

// leftQueue is when a history record's job left the queue: its archive
// entry time, else its last status change, else its completion.
func leftQueue(ad *classad.ClassAd) int64 {
	for _, attr := range []string{historyOrderAttr, "EnteredCurrentStatus", "CompletionDate"} {
		if v, ok := ad.EvaluateAttrNumber(attr); ok && v > 0 {
			return int64(v)
		}
	}
	return 0
}

// entry is a row and the ad it came from.
type entry struct {
	row Row
	ad  *classad.ClassAd
}

// collect reads the queue with cons and history with hcons and keeps the
// rows keep accepts, one per job or task: a job leaving the queue can be
// in both tables for a moment, and its history record is the final word.
// Deleted tasks and history records that left the queue before floor
// (Unix seconds; 0 for no window) are dropped here too, whatever the
// mirror matched. truncated reports that a table
// had more matches than the limit; the newest were kept.
func (a *activity) collect(ctx context.Context, cons, hcons string, floor int64, keep func(Row) bool) (map[string]entry, bool, error) {
	queue, qtrunc, qerr := a.read(ctx, tableJobs, cons, queueOrderAttr)
	hist, htrunc, herr := a.read(ctx, tableHistory, hcons, historyOrderAttr)
	if qerr != nil || herr != nil {
		return nil, false, errors.Join(qerr, herr)
	}
	out := map[string]entry{}
	now := a.now()
	for _, set := range []struct {
		ads     []*classad.ClassAd
		inQueue bool
	}{{queue, true}, {hist, false}} {
		for _, ad := range set.ads {
			if deleted, _ := ad.EvaluateAttrBool(tasks.AttrDeleted); deleted {
				continue
			}
			if !set.inQueue && leftQueue(ad) < floor {
				continue
			}
			row, ok := a.row(ad, set.inQueue, now)
			if !ok || !keep(row) {
				continue
			}
			out[row.Kind+" "+row.ID] = entry{row, ad}
		}
	}
	return out, qtrunc || htrunc, nil
}

// read reads up to the limit of rows matching constraint from table. When
// more match it reports truncated and keeps the newest by orderAttr: the
// mirror's own ordering when it has one, else the newest of what it
// returned.
func (a *activity) read(ctx context.Context, table, constraint, orderAttr string) ([]*classad.ClassAd, bool, error) {
	limit := cmp.Or(a.limit, maxRows)
	ads, err := a.mirror.Query(ctx, table, constraint, rowAttrs, limit+1)
	if err != nil || len(ads) <= limit {
		return ads, false, err
	}
	if nm, ok := a.mirror.(NewestMirror); ok {
		if top, err := nm.Newest(ctx, table, constraint, rowAttrs, orderAttr, limit); err == nil {
			return top, true, nil
		}
	}
	key := func(ad *classad.ClassAd) int64 {
		if table == tableHistory {
			return leftQueue(ad)
		}
		v, _ := ad.EvaluateAttrNumber(orderAttr)
		return int64(v)
	}
	slices.SortStableFunc(ads, func(x, y *classad.ClassAd) int { return cmp.Compare(key(y), key(x)) })
	return ads[:limit], true, nil
}

// Detail is one job or task with what its detail page shows beyond the
// row.
type Detail struct {
	Row
	// Job: the JobSpec it was submitted with, the fields accepted but
	// ignored, and its hold reason.
	JobSpec    any      `json:"job_spec,omitempty"`
	Notes      []string `json:"notes,omitempty"`
	HoldReason string   `json:"hold_reason,omitempty"`
	// Task: the request and the full result, when the ad holds it.
	Request any `json:"request,omitempty"`
	Output  any `json:"output,omitempty"`
}

// errNotFound: no such job or task of this owner.
var errNotFound = errors.New("no such job or task")

// maxOutput bounds the result output a detail page carries.
const maxOutput = 64 << 10

// detail returns one of owner's jobs ("<cluster>.<proc>") or tasks
// ("<cluster>.<proc>-<nonce>"). A job or task of another owner is
// errNotFound, as an unknown one is.
func (a *activity) detail(ctx context.Context, owner, kind, id string) (Detail, error) {
	if a.mirror == nil {
		return Detail{}, errNoMirror
	}
	var cluster, proc int
	switch kind {
	case "job":
		if _, err := fmt.Sscanf(id, "%d.%d", &cluster, &proc); err != nil || fmt.Sprintf("%d.%d", cluster, proc) != id {
			return Detail{}, errNotFound
		}
	case "task":
		var ok bool
		if cluster, proc, _, ok = tasks.ParseID(id); !ok {
			return Detail{}, errNotFound
		}
	default:
		return Detail{}, errNotFound
	}
	cons := fmt.Sprintf("Owner == %s && ClusterId == %d && ProcId == %d && RoutedFromJobId =?= undefined && %s =!= true",
		ownerscope.StringLit(owner), cluster, proc, tasks.AttrDeleted)
	ents, _, err := a.collect(ctx, cons, cons, 0, func(r Row) bool { return r.Owner == owner && r.Kind == kind && r.ID == id })
	if err != nil {
		return Detail{}, err
	}
	e, ok := ents[kind+" "+id]
	if !ok {
		return Detail{}, errNotFound
	}
	d := Detail{Row: e.row}
	if kind == "job" {
		if v, ok := e.ad.EvaluateAttrString(jobspec.AttrIriJobSpec); ok {
			if spec, err := jobspec.DecodeSpec(v); err == nil {
				d.JobSpec = spec
			}
		}
		if v, ok := e.ad.EvaluateAttrString(jobspec.AttrIriNotes); ok && v != "" {
			d.Notes = strings.Split(v, "; ")
		}
		d.HoldReason, _ = e.ad.EvaluateAttrString("HoldReason")
		return d, nil
	}
	s, _ := tasks.Summarize(e.ad, e.row.InQueue)
	d.Request = s.Args
	if s.Result != nil {
		out := (*s.Result)["output"]
		if str, ok := out.(string); ok && len(str) > maxOutput {
			out = str[:maxOutput] + "\n… (shortened)"
		}
		d.Output = out
	}
	return d, nil
}

// row converts one ad; ok is false for an ad that is neither an IRI job
// nor a task.
func (a *activity) row(ad *classad.ClassAd, inQueue bool, now time.Time) (Row, bool) {
	num := func(attr string) int64 {
		if v, ok := ad.EvaluateAttrNumber(attr); ok {
			return int64(v)
		}
		return 0
	}
	str := func(attr string) string { v, _ := ad.EvaluateAttrString(attr); return v }
	r := Row{
		Owner:     str("Owner"),
		Submitted: num("QDate"),
		Started:   num("JobStartDate"),
		Updated:   num("EnteredCurrentStatus"),
		InQueue:   inQueue,
	}
	r.Test, _ = ad.EvaluateAttrBool(jobspec.AttrIriTestJob)
	if !inQueue {
		r.Finished = cmp.Or(num("CompletionDate"), num("EnteredHistoryTime"))
	}
	if isTask, _ := ad.EvaluateAttrBool(tasks.AttrTask); isTask {
		s, ok := tasks.Summarize(ad, inQueue)
		if !ok {
			return Row{}, false
		}
		r.Kind, r.ID, r.Operation, r.State = "task", s.ID, s.Op, string(s.Status)
		r.Resource = a.resourceName(s.Resource)
		if p, ok := s.Args["path"].(string); ok {
			r.Path = p
		}
		if s.Status == "completed" || s.Status == "failed" {
			code := s.ExitCode
			r.ExitCode = &code
		}
		r.Result = resultSummary(s.Result, inQueue, string(s.Status))
		return r, true
	}
	if isJob, _ := ad.EvaluateAttrBool(jobspec.AttrIriJob); !isJob {
		return Row{}, false
	}
	id, ok := jobspec.JobID(ad)
	if !ok {
		return Row{}, false
	}
	st := jobspec.Status(ad, now, "")
	r.Kind, r.ID, r.State = "job", id, string(st.State)
	r.Name = str("JobBatchName")
	r.Resource = a.resourceName(str(jobspec.AttrIriResource))
	if st.Message != nil {
		r.Message = *st.Message
	}
	r.ExitCode = st.ExitCode
	return r, true
}

func (a *activity) resourceName(id string) string {
	if n, ok := a.resources[id]; ok {
		return n
	}
	return id
}

// maxResult is the length of a result summary.
const maxResult = 200

// resultSummary is the task result's output, shortened to one line of at
// most maxResult characters.
func resultSummary(res *map[string]any, inQueue bool, status string) string {
	if res == nil {
		if status == "completed" || status == "failed" {
			if inQueue {
				return "(result not read yet)"
			}
			return "(result no longer available)"
		}
		return ""
	}
	var s string
	switch out := (*res)["output"].(type) {
	case string:
		s = out
	case nil:
		return ""
	case []any:
		return fmt.Sprintf("%d entries", len(out))
	case map[string]any:
		// view, head and tail: the file's content and where it came from.
		if c, ok := out["content"].(string); ok {
			s = c
			break
		}
		b, err := json.Marshal(out)
		if err != nil {
			return ""
		}
		s = string(b)
	default:
		b, err := json.Marshal(out)
		if err != nil {
			return ""
		}
		s = string(b)
	}
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > maxResult {
		s = string(r[:maxResult]) + "…"
	}
	return s
}
