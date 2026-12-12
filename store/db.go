package store

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/htcondor/golang-htcondor/webapi/dbmirror"

	"github.com/bbockelm/htcondor-iri/internal/ratelimit"
)

// Mirror is a DB over htcondordb, reached through a dbmirror Locator whose
// token source presents the identity that owns the tables.
type Mirror struct {
	Locator *dbmirror.Locator
	// Gate bounds the calls to htcondordb; nil: no bound.
	Gate *ratelimit.Gate
}

var _ DB = Mirror{}

// Query implements DB.
func (m Mirror) Query(ctx context.Context, table, constraint string, limit int) ([]string, error) {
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
	rows, err := dbc.QueryTable(ctx, table, constraint, limit)
	if err == nil {
		return rows, nil
	}
	// A table nobody has written yet does not exist; that is an empty
	// table, not an error.
	if names, lerr := dbc.Tables(ctx); lerr == nil && !slices.ContainsFunc(names, func(n string) bool { return strings.EqualFold(n, table) }) {
		return nil, nil
	}
	return nil, err
}

// Put implements DB. Each ad replaces the stored ad under its key: the old
// ad is destroyed and the new one created in the same transaction.
func (m Mirror) Put(ctx context.Context, table string, ads map[string]string) error {
	done, err := m.Gate.Enter(ctx)
	if err != nil {
		return err
	}
	defer done()
	dbc, release, _, err := m.Locator.Client(ctx)
	if err != nil {
		return err
	}
	defer release()
	names, err := dbc.Tables(ctx)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(names, func(n string) bool { return strings.EqualFold(n, table) }) {
		if err := dbc.CreateTable(ctx, table); err != nil {
			return fmt.Errorf("creating table %s: %w", table, err)
		}
	}
	tx, err := dbc.BeginTable(ctx, table)
	if err != nil {
		return err
	}
	for _, key := range slices.Sorted(maps.Keys(ads)) {
		_, exists, err := tx.LookupClassAd(ctx, key)
		if err == nil && exists {
			err = tx.DestroyClassAd(ctx, key)
		}
		if err == nil {
			err = tx.NewClassAd(ctx, key, ads[key])
		}
		if err != nil {
			_ = tx.Abort(ctx)
			return fmt.Errorf("writing %s in %s: %w", key, table, err)
		}
	}
	return tx.Commit(ctx)
}

// Memory is a DB held in the process, for tests and development.
type Memory struct {
	mu     sync.Mutex
	tables map[string]map[string]string
	// Fail, when set, is returned by every call.
	Fail error
}

var _ DB = (*Memory)(nil)

// NewMemory returns an empty Memory.
func NewMemory() *Memory { return &Memory{tables: map[string]map[string]string{}} }

// Query implements DB. The constraint is evaluated against each ad.
func (m *Memory) Query(_ context.Context, table, constraint string, limit int) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Fail != nil {
		return nil, m.Fail
	}
	expr, err := classad.ParseExpr(constraint)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, key := range slices.Sorted(maps.Keys(m.tables[table])) {
		text := m.tables[table][key]
		ad, err := parseAd(text)
		if err != nil {
			return nil, err
		}
		if b, err := expr.Eval(ad).BoolValue(); err != nil || !b {
			continue
		}
		out = append(out, text)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

// Put implements DB.
func (m *Memory) Put(_ context.Context, table string, ads map[string]string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Fail != nil {
		return m.Fail
	}
	for _, text := range ads {
		if _, err := parseAd(text); err != nil {
			return err
		}
	}
	if m.tables == nil {
		m.tables = map[string]map[string]string{}
	}
	if m.tables[table] == nil {
		m.tables[table] = map[string]string{}
	}
	maps.Copy(m.tables[table], ads)
	return nil
}
