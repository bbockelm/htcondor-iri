// Package allocationtest has test doubles for package allocation.
package allocationtest

import (
	"context"
	"strconv"

	"github.com/PelicanPlatform/classad/classad"

	"github.com/bbockelm/htcondor-iri/account/allocation"
)

// SliceLog is an allocation.HistoryLog over the ads Ads returns, in that
// order: the position after record i is "i+1".
type SliceLog struct {
	Ads func() []*classad.ClassAd
}

var _ allocation.HistoryLog = SliceLog{}

// Head implements allocation.HistoryLog.
func (l SliceLog) Head(context.Context) ([]byte, error) {
	return []byte(strconv.Itoa(len(l.Ads()))), nil
}

// Read implements allocation.HistoryLog.
func (l SliceLog) Read(_ context.Context, cursor []byte, maxRecords int) (allocation.LogPage, error) {
	ads := l.Ads()
	var page allocation.LogPage
	pos, err := strconv.Atoi(string(cursor))
	if len(cursor) == 0 || err != nil || pos < 0 || pos > len(ads) {
		page.Reset, pos = true, 0
	}
	for pos < len(ads) && len(page.Records) < maxRecords {
		pos++
		page.Records = append(page.Records, allocation.LogRecord{Ad: ads[pos-1], Cursor: []byte(strconv.Itoa(pos))})
	}
	page.CaughtUp = pos == len(ads)
	return page, nil
}
