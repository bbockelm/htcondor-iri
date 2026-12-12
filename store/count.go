package store

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/PelicanPlatform/classad/dbrpc"
)

// CountBy returns, for each value of attr among the ads of table that
// match constraint, how many have it, counted by htcondordb. A string
// value is given without its quotes. A table that does not exist yet has
// no ads.
func (m Mirror) CountBy(ctx context.Context, table, constraint, attr string) (map[string]int, error) {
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
	rows, err := dbc.AggregateTable(ctx, table, constraint, []string{attr}, []dbrpc.AggSpec{{Func: dbrpc.AggCount, Arg: "*"}})
	if err != nil {
		if names, lerr := dbc.Tables(ctx); lerr == nil && !slices.ContainsFunc(names, func(n string) bool { return strings.EqualFold(n, table) }) {
			return map[string]int{}, nil
		}
		return nil, err
	}
	out := map[string]int{}
	for _, r := range rows {
		if len(r.Group) != 1 || len(r.Values) != 1 {
			continue
		}
		key := r.Group[0]
		if len(r.GroupValues) == 1 && r.GroupValues[0].IsString() {
			if s, err := r.GroupValues[0].StringValue(); err == nil {
				key = s
			}
		} else if s, err := strconv.Unquote(key); err == nil {
			key = s
		}
		n, _ := strconv.ParseFloat(r.Values[0], 64)
		out[key] += int(n)
	}
	return out, nil
}
