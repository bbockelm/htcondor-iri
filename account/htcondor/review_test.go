package htcondor

import (
	"context"
	"net/http"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
)

// TestReview_ProjectMembershipFromOwnJobAttribute: project membership is
// any ProjectName value on the caller's own jobs, an attribute the caller
// sets at submit or changes with condor_qedit. Tagging one idle job with
// another group's project makes that project the caller's, and its
// allocation reports every user's usage of it. DESIGN.md 4.7 takes the
// projects a user may charge from a mapfile or the AP's project list.
// Expected: a project named only by an attribute the caller controls is not
// the caller's (404 on its allocations).
func TestReview_ProjectMembershipFromOwnJobAttribute(t *testing.T) {
	m := &fakeMirror{tables: map[string][]*classad.ClassAd{
		TableJobs: {
			// carol's only job, retagged by carol.
			ad(t, `[Owner = "carol"; ProjectName = "BobOnly"; QDate = 1797000000]`),
		},
		TableHistory: {
			ad(t, `[Owner = "bob"; ProjectName = "BobOnly"; RemoteWallClockTime = 36000; RequestCpus = 1]`),
		},
	}}
	s := newSource(t, m, Options{DefaultAllocation: 100})
	carol := alice
	carol.LocalUser, carol.Project = "carol", ""
	allocs, err := s.ProjectAllocations(context.Background(), carol, "BobOnly")
	if !isStatus(err, http.StatusNotFound) {
		t.Errorf("carol read BobOnly's allocation (%+v, err %v); want 404", allocs, err)
	}
}
