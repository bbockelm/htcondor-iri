package store

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/db"
	"github.com/PelicanPlatform/classad/dbrpc"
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

var (
	_ DB      = Mirror{}
	_ Swapper = Mirror{}
	_ Swapper = (*Memory)(nil)
)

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

// QueryKeys returns the keys of table's ads matching constraint. A table
// that does not exist yet has none.
func (m Mirror) QueryKeys(ctx context.Context, table, constraint string) ([]string, error) {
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
	keys, err := dbc.QueryKeysTable(ctx, table, constraint)
	if err == nil {
		return keys, nil
	}
	if names, lerr := dbc.Tables(ctx); lerr == nil && !slices.ContainsFunc(names, func(n string) bool { return strings.EqualFold(n, table) }) {
		return nil, nil
	}
	return nil, err
}

// Put implements DB. Each ad replaces the stored ad under its key: the old
// ad is destroyed and the new one created in the same transaction.
func (m Mirror) Put(ctx context.Context, table string, ads map[string]string) error {
	return m.Write(ctx, table, ads, nil)
}

// Write stores each ad of puts under its key and removes the ads under
// deletes, in one transaction on table, creating the table if it does not
// exist. A put replaces the stored ad; deleting an absent key does
// nothing.
func (m Mirror) Write(ctx context.Context, table string, puts map[string]string, deletes []string) error {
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
	for _, key := range deletes {
		if _, ok := puts[key]; ok {
			continue
		}
		_, exists, err := tx.LookupClassAd(ctx, key)
		if err == nil && exists {
			err = tx.DestroyClassAd(ctx, key)
		}
		if err != nil {
			_ = tx.Abort(ctx)
			return fmt.Errorf("removing %s from %s: %w", key, table, err)
		}
	}
	for _, key := range slices.Sorted(maps.Keys(puts)) {
		_, exists, err := tx.LookupClassAd(ctx, key)
		if err == nil && exists {
			err = tx.DestroyClassAd(ctx, key)
		}
		if err == nil {
			err = tx.NewClassAd(ctx, key, puts[key])
		}
		if err != nil {
			_ = tx.Abort(ctx)
			return fmt.Errorf("writing %s in %s: %w", key, table, err)
		}
	}
	return tx.Commit(ctx)
}

// ReplaceIf implements Swapper, creating the table if it does not exist:
// htcondordb's transactions are optimistic,
// so of two transactions that both replace key, the second to commit gets
// a conflict and writes nothing.
func (m Mirror) ReplaceIf(ctx context.Context, table, key string, match func(old string, exists bool) bool, text string) (bool, error) {
	done, err := m.Gate.Enter(ctx)
	if err != nil {
		return false, err
	}
	defer done()
	dbc, release, _, err := m.Locator.Client(ctx)
	if err != nil {
		return false, err
	}
	defer release()
	names, err := dbc.Tables(ctx)
	if err != nil {
		return false, err
	}
	if !slices.ContainsFunc(names, func(n string) bool { return strings.EqualFold(n, table) }) {
		if err := dbc.CreateTable(ctx, table); err != nil {
			return false, fmt.Errorf("creating table %s: %w", table, err)
		}
	}
	tx, err := dbc.BeginTable(ctx, table)
	if err != nil {
		return false, err
	}
	old, exists, err := tx.LookupClassAd(ctx, key)
	if err != nil {
		_ = tx.Abort(ctx)
		return false, err
	}
	if !match(old, exists) {
		_ = tx.Abort(ctx)
		return false, nil
	}
	if exists {
		if err := tx.DestroyClassAd(ctx, key); err != nil {
			_ = tx.Abort(ctx)
			return false, err
		}
	}
	if err := tx.NewClassAd(ctx, key, text); err != nil {
		_ = tx.Abort(ctx)
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		var conflict *db.ConflictError
		if errors.As(err, &conflict) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// DeleteIf removes the ad under key in one transaction when match accepts
// it. It reports whether it removed one: false when there is none, when
// match refused, or when another writer changed the ad first.
func (m Mirror) DeleteIf(ctx context.Context, table, key string, match func(old string) bool) (bool, error) {
	done, err := m.Gate.Enter(ctx)
	if err != nil {
		return false, err
	}
	defer done()
	dbc, release, _, err := m.Locator.Client(ctx)
	if err != nil {
		return false, err
	}
	defer release()
	names, err := dbc.Tables(ctx)
	if err != nil {
		return false, err
	}
	if !slices.ContainsFunc(names, func(n string) bool { return strings.EqualFold(n, table) }) {
		return false, nil
	}
	tx, err := dbc.BeginTable(ctx, table)
	if err != nil {
		return false, err
	}
	old, exists, err := tx.LookupClassAd(ctx, key)
	if err != nil {
		_ = tx.Abort(ctx)
		return false, err
	}
	if !exists || !match(old) {
		_ = tx.Abort(ctx)
		return false, nil
	}
	if err := tx.DestroyClassAd(ctx, key); err != nil {
		_ = tx.Abort(ctx)
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		var conflict *db.ConflictError
		if errors.As(err, &conflict) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// Sum returns the number of ads of table matching constraint and the sum
// of each of attrs over them, computed by htcondordb. An attribute that is
// not a number in an ad adds nothing. A table that does not exist yet sums
// to zero.
func (m Mirror) Sum(ctx context.Context, table, constraint string, attrs []string) ([]float64, int, error) {
	done, err := m.Gate.Enter(ctx)
	if err != nil {
		return nil, 0, err
	}
	defer done()
	dbc, release, _, err := m.Locator.Client(ctx)
	if err != nil {
		return nil, 0, err
	}
	defer release()
	aggs := []dbrpc.AggSpec{{Func: dbrpc.AggCount, Arg: "*"}}
	for _, a := range attrs {
		aggs = append(aggs, dbrpc.AggSpec{Func: dbrpc.AggSum, Arg: a})
	}
	rows, err := dbc.AggregateTable(ctx, table, constraint, nil, aggs)
	if err != nil {
		if names, lerr := dbc.Tables(ctx); lerr == nil && !slices.ContainsFunc(names, func(n string) bool { return strings.EqualFold(n, table) }) {
			return make([]float64, len(attrs)), 0, nil
		}
		return nil, 0, err
	}
	sums := make([]float64, len(attrs))
	if len(rows) == 0 || len(rows[0].Values) != len(aggs) {
		return sums, 0, nil
	}
	n, _ := strconv.ParseFloat(rows[0].Values[0], 64)
	for i := range attrs {
		if f, err := strconv.ParseFloat(rows[0].Values[i+1], 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			sums[i] = f
		}
	}
	return sums, int(n), nil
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

// QueryKeys implements Mirror.QueryKeys in memory.
func (m *Memory) QueryKeys(_ context.Context, table, constraint string) ([]string, error) {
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
		ad, err := parseAd(m.tables[table][key])
		if err != nil {
			return nil, err
		}
		if b, err := expr.Eval(ad).BoolValue(); err == nil && b {
			out = append(out, key)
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

// Write implements Mirror.Write in memory.
func (m *Memory) Write(_ context.Context, table string, puts map[string]string, deletes []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Fail != nil {
		return m.Fail
	}
	for _, text := range puts {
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
	for _, k := range deletes {
		delete(m.tables[table], k)
	}
	maps.Copy(m.tables[table], puts)
	return nil
}

// Sum implements Mirror.Sum in memory.
func (m *Memory) Sum(ctx context.Context, table, constraint string, attrs []string) ([]float64, int, error) {
	rows, err := m.Query(ctx, table, constraint, 0)
	if err != nil {
		return nil, 0, err
	}
	sums := make([]float64, len(attrs))
	for _, r := range rows {
		ad, err := parseAd(r)
		if err != nil {
			return nil, 0, err
		}
		for i, a := range attrs {
			if f, ok := ad.EvaluateAttrNumber(a); ok {
				sums[i] += f
			}
		}
	}
	return sums, len(rows), nil
}

// ReplaceIf implements Swapper in memory.
func (m *Memory) ReplaceIf(_ context.Context, table, key string, match func(old string, exists bool) bool, text string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Fail != nil {
		return false, m.Fail
	}
	if _, err := parseAd(text); err != nil {
		return false, err
	}
	old, exists := m.tables[table][key]
	if !match(old, exists) {
		return false, nil
	}
	if m.tables == nil {
		m.tables = map[string]map[string]string{}
	}
	if m.tables[table] == nil {
		m.tables[table] = map[string]string{}
	}
	m.tables[table][key] = text
	return true, nil
}

// DeleteIf implements Mirror.DeleteIf in memory.
func (m *Memory) DeleteIf(_ context.Context, table, key string, match func(old string) bool) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Fail != nil {
		return false, m.Fail
	}
	old, exists := m.tables[table][key]
	if !exists || !match(old) {
		return false, nil
	}
	delete(m.tables[table], key)
	return true, nil
}

// Keys returns the keys of table, sorted.
func (m *Memory) Keys(table string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Sorted(maps.Keys(m.tables[table]))
}
