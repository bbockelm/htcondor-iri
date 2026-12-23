package apcompute

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/webapi/dbmirror"

	"github.com/bbockelm/htcondor-iri/condor"
	"github.com/bbockelm/htcondor-iri/internal/ratelimit"
)

// Action is a job action the backend takes on one job.
type Action int

// Actions.
const (
	ActRemove Action = iota
	ActRelease
)

// ActionResult is the schedd's answer for one job.
type ActionResult = htcondor.ActionResult

// Schedd is what the backend needs from the schedd. Every call is made
// with a ctx from AsUser, so the schedd sees the user, not the server.
type Schedd interface {
	// Name is the schedd's name, reported in meta_data ("" if unknown).
	Name() string
	// Submit submits a submit file and returns the new cluster id.
	Submit(ctx context.Context, file string) (int, error)
	// Query reads the live queue. withClusterAds includes cluster ads.
	Query(ctx context.Context, constraint string, attrs []string, limit int, withClusterAds bool) ([]*classad.ClassAd, error)
	// History reads the schedd's own history, newest first.
	History(ctx context.Context, constraint string, attrs []string, limit int) ([]*classad.ClassAd, error)
	// Edit sets attributes (ClassAd expressions) on one job.
	Edit(ctx context.Context, cluster, proc int, attrs map[string]string) error
	// Act removes or releases one job ("cluster.proc") and reports the
	// schedd's answer for it.
	Act(ctx context.Context, action Action, id, reason string) (ActionResult, error)
}

// Mirror reads the htcondordb mirror of the schedd's queue ("jobs") and
// history ("history"), as the server's own account.
type Mirror interface {
	Query(ctx context.Context, table, constraint string, attrs []string, limit int) ([]*classad.ClassAd, error)
}

// Mirror tables in htcondordb's ScheddSync mode.
const (
	TableJobs    = "jobs"
	TableHistory = "history"
)

// historyScanLimit bounds a fallback read of the schedd's own history:
// the newest records, which is where a job that just left the queue is.
const historyScanLimit = 10000

// FromConn returns the Schedd and Mirror for conn. The Mirror is nil when
// conn has no htcondordb locator.
func FromConn(conn *condor.Conn) (Schedd, Mirror) {
	s := &connSchedd{conn: conn}
	if loc := conn.Mirror(); loc != nil {
		return s, &locatorMirror{loc: loc, gate: conn.MirrorGate()}
	}
	return s, nil
}

type connSchedd struct {
	conn *condor.Conn
}

// schedd waits for room for one schedd operation (EnterSchedd) and
// returns the schedd and the function that ends the operation.
func (c *connSchedd) schedd(ctx context.Context) (*htcondor.Schedd, func(), error) {
	done, err := c.conn.EnterSchedd(ctx)
	if err != nil {
		return nil, nil, err
	}
	s, err := c.conn.Schedd(ctx)
	if err != nil {
		done()
		return nil, nil, err
	}
	return s, done, nil
}

// Name is the located schedd's name. It waits at most a moment for a
// first lookup: the name is informational.
func (c *connSchedd) Name() string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	s, err := c.conn.Schedd(ctx)
	if err != nil {
		return ""
	}
	return s.Name()
}

func (c *connSchedd) Submit(ctx context.Context, file string) (int, error) {
	s, done, err := c.schedd(ctx)
	if err != nil {
		return 0, err
	}
	defer done()
	id, err := s.Submit(ctx, file)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(id)
}

func (c *connSchedd) Query(ctx context.Context, constraint string, attrs []string, limit int, withClusterAds bool) ([]*classad.ClassAd, error) {
	s, done, err := c.schedd(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	opts := &htcondor.QueryOptions{Limit: limit, Projection: attrs}
	if withClusterAds {
		opts.FetchOpts = htcondor.FetchIncludeClusterAd
	}
	ads, _, err := s.QueryWithOptions(ctx, constraint, opts)
	return ads, err
}

func (c *connSchedd) History(ctx context.Context, constraint string, attrs []string, limit int) ([]*classad.ClassAd, error) {
	s, done, err := c.schedd(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	return s.QueryHistoryWithOptions(ctx, constraint, &htcondor.HistoryQueryOptions{
		Limit: limit, Projection: attrs, ScanLimit: historyScanLimit, Backwards: true,
	})
}

func (c *connSchedd) Edit(ctx context.Context, cluster, proc int, attrs map[string]string) error {
	s, done, err := c.schedd(ctx)
	if err != nil {
		return err
	}
	defer done()
	return s.EditJob(ctx, cluster, proc, attrs, nil)
}

func (c *connSchedd) Act(ctx context.Context, action Action, id, reason string) (ActionResult, error) {
	s, done, err := c.schedd(ctx)
	if err != nil {
		return htcondor.AR_ERROR, err
	}
	defer done()
	ja := htcondor.JA_REMOVE_JOBS
	if action == ActRelease {
		ja = htcondor.JA_RELEASE_JOBS
	}
	res, err := s.ActOnJobsByID(ctx, ja, []string{id}, reason)
	var refused *htcondor.JobActionRefusedError
	if errors.As(err, &refused) && refused.Results != nil {
		res, err = refused.Results, nil
	}
	if err != nil {
		return htcondor.AR_ERROR, err
	}
	if r, ok := res.Jobs[id]; ok {
		return r, nil
	}
	if res.Success > 0 {
		return htcondor.AR_SUCCESS, nil
	}
	return htcondor.AR_NOT_FOUND, nil
}

type locatorMirror struct {
	loc  *dbmirror.Locator
	gate *ratelimit.Gate
}

// WatchEvent is one change to a mirror table, as the web interface's
// live updates read it.
type WatchEvent struct {
	Kind   uint8 // 0 upsert, 1 delete, 2 reset, 3 synced, 4 resync (db.WatchKind)
	Key    string
	AdText string
}

// Watch streams the changes to table from now on, until ctx ends or the
// returned stop is called; the channel closes when the stream ends. A
// watch is one long-lived stream, not a call: it takes no slot of the
// mirror gate, whose lanes bound the calls in progress. The web
// interface keeps two (jobs and history) for the whole server.
func (m *locatorMirror) Watch(ctx context.Context, table string) (<-chan WatchEvent, func(), error) {
	dbc, release, _, err := m.loc.Client(ctx)
	if err != nil {
		return nil, nil, err
	}
	wctx, cancel := context.WithCancel(ctx)
	head, err := dbc.WatchHead(wctx, table)
	if err != nil {
		cancel()
		release()
		return nil, nil, err
	}
	in, stop, err := dbc.WatchTable(wctx, table, head)
	if err != nil {
		cancel()
		release()
		return nil, nil, err
	}
	out := make(chan WatchEvent, 64)
	go func() {
		defer close(out)
		for ev := range in {
			select {
			case out <- WatchEvent{Kind: ev.Kind, Key: ev.Key, AdText: ev.AdText}:
			case <-wctx.Done():
				return
			}
		}
	}()
	var once sync.Once
	return out, func() {
		once.Do(func() {
			cancel()
			stop()
			release()
		})
	}, nil
}

// Newest reads the k rows of one table with the largest orderAttr, newest
// first, ordered by htcondordb (TopK).
func (m *locatorMirror) Newest(ctx context.Context, table, constraint string, attrs []string, orderAttr string, k int) ([]*classad.ClassAd, error) {
	done, err := m.gate.Enter(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	dbc, release, _, err := m.loc.Client(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	rows, err := dbc.TopK(ctx, table, constraint, attrs, orderAttr, true, k)
	if err != nil {
		return nil, err
	}
	return parseRows(table, rows)
}

// Query reads rows from one table. Both tables answer QueryRawProject in
// the old ClassAd syntax.
func (m *locatorMirror) Query(ctx context.Context, table, constraint string, attrs []string, limit int) ([]*classad.ClassAd, error) {
	done, err := m.gate.Enter(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	dbc, release, _, err := m.loc.Client(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	rows, err := dbc.QueryRawProject(ctx, table, constraint, attrs, limit)
	if err != nil {
		return nil, err
	}
	return parseRows(table, rows)
}

// parseRows parses old-ClassAd rows of table.
func parseRows(table string, rows []string) ([]*classad.ClassAd, error) {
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
