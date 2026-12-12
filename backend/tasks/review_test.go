package tasks

import (
	"context"
	"net/http"
	"testing"

	"github.com/bbockelm/htcondor-iri/api"
	"github.com/bbockelm/htcondor-iri/fsop"
	"github.com/bbockelm/htcondor-iri/iri"
)

// TestReview_DeletedTaskUnderAnotherSpelling: ParseID accepts leading
// zeros ("0100.00-<nonce>" is job 100.0), but the in-process deletion
// memory is keyed by the id string as given. While the mirror has not yet
// shown IriTaskDeleted, the same task under a zero-padded id is found
// again. Expected: only the canonical form is a valid id (or deletion is
// remembered by job), so the deleted task is 404 under any spelling.
func TestReview_DeletedTaskUnderAnotherSpelling(t *testing.T) {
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

// TestReview_DownloadLimitFitsTheSandbox: a download's result.json carries
// the file in base64 (4/3 of its size), and CondorQueue.Fetch refuses a
// sandbox over maxSandbox (64 MiB). A download limit above about 48 MiB is
// accepted by configuration and by New, but every download near the limit
// then fails to be read, and Get answers 503 on each poll until retention.
// Expected: New refuses limits whose results cannot be fetched.
func TestReview_DownloadLimitFitsTheSandbox(t *testing.T) {
	_, err := New(Options{Queue: newFakeQueue(), Limits: fsop.Limits{Download: 100 << 20}})
	if err == nil {
		t.Errorf("New accepted a 100 MiB download limit; its results exceed the %d-byte sandbox Fetch accepts", maxSandbox)
	}
}
