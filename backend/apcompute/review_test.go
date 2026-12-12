package apcompute

import (
	"context"
	"net/http"
	"testing"
)

// TestReview_AccountMustBeTheCallers: DESIGN.md 4.3 requires
// attributes.account to be one of the caller's projects. Nothing enforces
// it: jobspec.Options.CheckAccount is never set by cmd/htcondor-iri
// (newAPCompute), and its signature carries no caller to check against,
// so the Backend accepts any well-formed account name and writes it into
// the job's accounting attribute (ProjectName, or accounting_group).
// Expected: an account that is not one of the caller's projects is 422.
func TestReview_AccountMustBeTheCallers(t *testing.T) {
	e := newEnv(t)
	spec := echoSpec("x")
	spec.Attributes.Account = ptr("someone-elses-project")
	_, err := e.b.Submit(context.Background(), alice, resID, spec, "")
	wantStatus(t, err, http.StatusUnprocessableEntity)
}
