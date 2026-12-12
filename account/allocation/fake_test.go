package allocation

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"

	"github.com/bbockelm/htcondor-iri/store"
)

var t0 = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

// clock is a settable time source.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// fakeMirror evaluates constraints against in-memory jobs and history,
// so the constraints the reconciler builds are exercised.
type fakeMirror struct {
	mu      sync.Mutex
	tables  map[string][]*classad.ClassAd
	queries int
	// loose makes queries of the jobs table answer every row, whatever
	// the constraint: a mirror the caller must not trust.
	loose bool
	// jobsConstraints records the constraints of jobs-table queries.
	jobsConstraints []string
}

func newFakeMirror() *fakeMirror {
	return &fakeMirror{tables: map[string][]*classad.ClassAd{}}
}

func mustAd(t *testing.T, text string) *classad.ClassAd {
	t.Helper()
	a, err := classad.Parse(text)
	if err != nil {
		t.Fatalf("parse %s: %v", text, err)
	}
	return a
}

func (m *fakeMirror) add(table string, ads ...*classad.ClassAd) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tables[table] = append(m.tables[table], ads...)
}

// remove drops the ads of table whose GlobalJobId is gjid.
func (m *fakeMirror) remove(table, gjid string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tables[table] = slices.DeleteFunc(m.tables[table], func(a *classad.ClassAd) bool { return str(a, "GlobalJobId") == gjid })
}

func (m *fakeMirror) match(table, constraint string) ([]*classad.ClassAd, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.queries++
	if table == TableJobs {
		m.jobsConstraints = append(m.jobsConstraints, constraint)
	}
	expr, err := classad.ParseExpr(constraint)
	if err != nil {
		return nil, err
	}
	var out []*classad.ClassAd
	for _, a := range m.tables[table] {
		if m.loose && table == TableJobs {
			out = append(out, a)
			continue
		}
		if b, err := expr.Eval(a).BoolValue(); err == nil && b {
			out = append(out, a)
		}
	}
	return out, nil
}

func (m *fakeMirror) Query(_ context.Context, table, constraint string, _ []string, limit int) ([]*classad.ClassAd, error) {
	out, err := m.match(table, constraint)
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, err
}

func (m *fakeMirror) Ascending(_ context.Context, table, constraint string, _ []string, orderAttr string, limit int) ([]*classad.ClassAd, error) {
	out, err := m.match(table, constraint)
	if err != nil {
		return nil, err
	}
	out = slices.DeleteFunc(out, func(a *classad.ClassAd) bool { _, ok := a.EvaluateAttrInt(orderAttr); return !ok })
	slices.SortStableFunc(out, func(a, b *classad.ClassAd) int {
		x, _ := a.EvaluateAttrInt(orderAttr)
		y, _ := b.EvaluateAttrInt(orderAttr)
		return int(x - y)
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// fakeLog is a HistoryLog: the history in the order records were added.
// A cursor is "epoch:position"; rotate drops the oldest records, crash
// starts a new epoch, as htcondordb's archive watch does.
type fakeLog struct {
	mu    sync.Mutex
	epoch int
	recs  []*classad.ClassAd
	floor int
	reads int
}

func (l *fakeLog) append(ads ...*classad.ClassAd) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.recs = append(l.recs, ads...)
}

func (l *fakeLog) cursor(pos int) []byte { return []byte(fmt.Sprintf("%d:%d", l.epoch, pos)) }

func (l *fakeLog) Head(context.Context) ([]byte, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.cursor(len(l.recs)), nil
}

func (l *fakeLog) Read(_ context.Context, cursor []byte, maxRecords int) (LogPage, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.reads++
	var page LogPage
	pos := l.floor
	var epoch, at int
	if n, err := fmt.Sscanf(string(cursor), "%d:%d", &epoch, &at); len(cursor) == 0 || err != nil || n != 2 ||
		epoch != l.epoch || at < l.floor || at > len(l.recs) {
		page.Reset = true
	} else {
		pos = at
	}
	for pos < len(l.recs) && len(page.Records) < maxRecords {
		pos++
		page.Records = append(page.Records, LogRecord{Ad: l.recs[pos-1], Cursor: l.cursor(pos)})
	}
	page.CaughtUp = pos == len(l.recs)
	return page, nil
}

// rotate drops the oldest n records from the log and the history.
func (e *env) rotate(n int) {
	e.log.mu.Lock()
	dropped := e.log.recs[e.log.floor : e.log.floor+n]
	e.log.floor += n
	e.log.mu.Unlock()
	for _, ad := range dropped {
		e.mirror.remove(TableHistory, str(ad, "GlobalJobId"))
	}
}

// failingDB is a store.Memory whose Write fails once writes reaches
// failAt (counting from 1); 0 never fails.
type failingDB struct {
	*store.Memory
	mu     sync.Mutex
	writes int
	failAt int
}

var errInjected = errors.New("injected write failure")

func (f *failingDB) Write(ctx context.Context, table string, puts map[string]string, deletes []string) error {
	f.mu.Lock()
	f.writes++
	fail := f.failAt > 0 && f.writes >= f.failAt
	f.mu.Unlock()
	if fail {
		return errInjected
	}
	return f.Memory.Write(ctx, table, puts, deletes)
}

type env struct {
	t      *testing.T
	db     *failingDB
	store  *Store
	mirror *fakeMirror
	log    *fakeLog
	clock  *clock
}

// finish adds finished jobs to the history: its table and its log.
func (e *env) finish(ads ...*classad.ClassAd) {
	e.mirror.add(TableHistory, ads...)
	e.log.append(ads...)
}

func newEnv(t *testing.T) *env {
	c := &clock{t: t0}
	db := &failingDB{Memory: store.NewMemory()}
	s := NewStore(db, "fac")
	s.Now = c.Now
	return &env{t: t, db: db, store: s, mirror: newFakeMirror(), log: &fakeLog{}, clock: c}
}

func (e *env) reconciler(o ReconcilerOptions) *Reconciler {
	e.t.Helper()
	o.Store, o.Mirror, o.Log, o.Now = e.store, e.mirror, e.log, e.clock.Now
	r, err := NewReconciler(o)
	if err != nil {
		e.t.Fatal(err)
	}
	return r
}

func (e *env) pass(r *Reconciler) PassResult {
	e.t.Helper()
	res, err := r.Pass(context.Background())
	if err != nil {
		e.t.Fatalf("pass: %v", err)
	}
	return res
}

// ledgerJobs is the number of job entries in the ledger.
func (e *env) ledgerJobs() int {
	e.t.Helper()
	entries, err := e.store.Entries(context.Background(), "", 0)
	if err != nil {
		e.t.Fatal(err)
	}
	n := 0
	for _, en := range entries {
		if en.Kind == KindJob {
			n++
		}
	}
	return n
}

func (e *env) usage(project, owner string) Usage {
	e.t.Helper()
	u, err := e.store.Usage(context.Background(), project, owner, time.Unix(0, 0), t0.Add(10000*time.Hour), e.clock.Now())
	if err != nil {
		e.t.Fatal(err)
	}
	return u
}

func near(a, b float64) bool {
	d := a - b
	return d < 1e-6 && d > -1e-6
}
