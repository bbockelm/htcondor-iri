package htcondor

import (
	"context"
	"net/http"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
)

// TestProjectMembershipFromOwnJobAttribute: the projects a user may
// read and charge come from the project map (IRI_ACCOUNT_PROJECT_MAP) and
// the token. A ProjectName value on the user's own jobs, which the user
// sets at submit or with condor_qedit, does not add a project: its
// allocations answer 404.
func TestProjectMembershipFromOwnJobAttribute(t *testing.T) {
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
