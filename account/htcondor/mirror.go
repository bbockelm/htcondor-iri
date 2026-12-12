package htcondor

import (
	"context"
	"fmt"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/htcondor/golang-htcondor/webapi/dbmirror"

	"github.com/bbockelm/htcondor-iri/internal/ratelimit"
)

// LocatorMirror is a Mirror over an htcondordb locator.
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
		ad, err := classad.ParseOld(r)
		if err != nil {
			return nil, fmt.Errorf("parsing a %s row: %w", table, err)
		}
		ads = append(ads, ad)
	}
	return ads, nil
}
