package htcondor

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/htcondor/golang-htcondor/webapi/dbmirror"

	"github.com/bbockelm/htcondor-iri/account/allocation"
	"github.com/bbockelm/htcondor-iri/internal/ratelimit"
)

// LocatorMirror is a Mirror, and an allocation.Mirror, over the server's
// htcondordb locator (condor.Conn.Mirror), the one client every backend
// reaches htcondordb through.
type LocatorMirror struct {
	Locator *dbmirror.Locator
	// Gate bounds the calls to htcondordb; nil: no bound.
	Gate *ratelimit.Gate
}

// Query implements Mirror.
func (m LocatorMirror) Query(ctx context.Context, table, constraint string, attrs []string, limit int) ([]*classad.ClassAd, error) {
	done, err := m.Gate.Enter(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	dbc, release, _, err := m.Locator.Client(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	rows, err := dbc.QueryRawProject(ctx, table, constraint, attrs, limit)
	if err != nil {
		return nil, err
	}
	ads := make([]*classad.ClassAd, 0, len(rows))
	for _, r := range rows {
		ad, err := parseRow(r)
		if err != nil {
			return nil, fmt.Errorf("parsing a %s row: %w", table, err)
		}
		ads = append(ads, ad)
	}
	return ads, nil
}

// Ascending implements allocation.Mirror with htcondordb's TopK: the
// ordering is done by htcondordb, so a page of the history costs one
// bounded read.
func (m LocatorMirror) Ascending(ctx context.Context, table, constraint string, attrs []string, orderAttr string, limit int) ([]*classad.ClassAd, error) {
	done, err := m.Gate.Enter(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	dbc, release, _, err := m.Locator.Client(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	rows, err := dbc.TopK(ctx, table, constraint, attrs, orderAttr, false, limit)
	if err != nil {
		return nil, err
	}
	ads := make([]*classad.ClassAd, 0, len(rows))
	for _, r := range rows {
		ad, err := parseRow(r)
		if err != nil {
			return nil, fmt.Errorf("parsing a %s row: %w", table, err)
		}
		ads = append(ads, ad)
	}
	return ads, nil
}

// parseRow reads a row in either ClassAd syntax.
func parseRow(r string) (*classad.ClassAd, error) {
	if t := strings.TrimSpace(r); strings.HasPrefix(t, "[") {
		return classad.Parse(t)
	}
	return classad.ParseOld(r)
}

// LocatorLog is an allocation.HistoryLog over htcondordb's watch of the
// history archive, reached through the server's htcondordb locator. The
// archive's watch cursor is a durable position in the order records were
// added: catch-up from a cursor replays what was added after it, oldest
// first, and ends with a synced event; a cursor the archive no longer
// holds starts with a reset event and replays from the oldest record.
type LocatorLog struct {
	Locator *dbmirror.Locator
	// Gate bounds the calls to htcondordb; a read holds one call for as
	// long as it streams. nil: no bound.
	Gate *ratelimit.Gate
	// Idle ends a read that has seen no event for this long, as caught
	// up; for a server that does not send the synced event. Default 30 s.
	Idle time.Duration
}

// Watch event kinds (db.WatchKind).
const (
	watchUpsert = 0
	watchReset  = 2
	watchSynced = 3
	watchResync = 4
)

// Head implements allocation.HistoryLog.
func (l LocatorLog) Head(ctx context.Context) ([]byte, error) {
	done, err := l.Gate.Enter(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	dbc, release, _, err := l.Locator.Client(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	return dbc.WatchHead(ctx, allocation.TableHistory)
}

// Read implements allocation.HistoryLog.
func (l LocatorLog) Read(ctx context.Context, cursor []byte, maxRecords int) (allocation.LogPage, error) {
	var page allocation.LogPage
	done, err := l.Gate.Enter(ctx)
	if err != nil {
		return page, err
	}
	defer done()
	dbc, release, _, err := l.Locator.Client(ctx)
	if err != nil {
		return page, err
	}
	defer release()
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()
	events, stop, err := dbc.WatchTable(wctx, allocation.TableHistory, cursor)
	if err != nil {
		return page, err
	}
	defer stop()
	idle := l.Idle
	if idle <= 0 {
		idle = 30 * time.Second
	}
	timer := time.NewTimer(idle)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return page, ctx.Err()
		case <-timer.C:
			page.CaughtUp = true
			return page, nil
		case ev, ok := <-events:
			if !ok {
				return page, nil
			}
			timer.Reset(idle)
			switch ev.Kind {
			case watchUpsert:
				ad, err := parseRow(ev.AdText)
				if err != nil {
					return page, fmt.Errorf("parsing a history record: %w", err)
				}
				page.Records = append(page.Records, allocation.LogRecord{Ad: ad, Cursor: ev.Cursor})
				if len(page.Records) >= maxRecords {
					return page, nil
				}
			case watchReset:
				page.Reset = true
			case watchSynced:
				page.CaughtUp = true
				return page, nil
			case watchResync:
				return page, nil
			}
		}
	}
}
