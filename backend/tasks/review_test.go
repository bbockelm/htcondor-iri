package tasks

import (
	"context"
	"net/http"
	"testing"

	"github.com/bbockelm/htcondor-iri/api"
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
