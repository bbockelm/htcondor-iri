package tasks

import (
	"context"
	"net/http"
	"testing"

	"github.com/bbockelm/htcondor-iri/api"
	"github.com/bbockelm/htcondor-iri/fsop"
	"github.com/bbockelm/htcondor-iri/iri"
)

// TestDeletedTaskUnderAnotherSpelling: a deleted task is 404 under a
// zero-padded spelling of its id ("0100.00-<nonce>" for job 100.0) too,
// including while the mirror has not yet shown IriTaskDeleted.
func TestDeletedTaskUnderAnotherSpelling(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	id, c := e.submit(alice, iri.OpLs, api.PostLsRequest{Path: e.root})
	if _, err := e.ts.Delete(ctx, alice, id); err != nil {
		t.Fatal(err)
	}
	// The mirror lags: the deletion mark is not visible yet.
	e.q.set(c, func(j *fakeJob) { j.Deleted = false })
	_, _, nonce, _ := ParseID(id)
	padded := "0" + FormatID(c, 0, nonce)
	_, err := e.ts.Get(ctx, alice, padded)
	wantStatus(t, err, http.StatusNotFound)
}

// TestDownloadLimitFitsTheSandbox: a download's result.json carries
// the file in base64 (4/3 of its size), and CondorQueue.Fetch refuses a
// sandbox over maxSandbox (64 MiB). New refuses a download limit whose
// results would not fit.
func TestDownloadLimitFitsTheSandbox(t *testing.T) {
	_, err := New(Options{Queue: newFakeQueue(), Limits: fsop.Limits{Download: 100 << 20}})
	if err == nil {
		t.Errorf("New accepted a 100 MiB download limit; its results exceed the %d-byte sandbox Fetch accepts", maxSandbox)
	}
}
