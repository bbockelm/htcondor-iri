package apcompute

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/bbockelm/htcondor-iri/principal"
)

// TestReview_AccountMustBeTheCallers: DESIGN.md 4.3 requires
// attributes.account to be one of the caller's projects. Nothing enforces
// it: jobspec.Options.CheckAccount was never set by cmd/htcondor-iri
// (newAPCompute), and its signature carried no caller to check against,
// so the Backend accepted any well-formed account name and wrote it into
// the job's accounting attribute (ProjectName, or accounting_group).
// Expected: an account that is not one of the caller's projects is a 422
// naming attributes.account.
func TestReview_AccountMustBeTheCallers(t *testing.T) {
	e := newEnv(t)
	spec := echoSpec("x")
	spec.Attributes.Account = ptr("someone-elses-project")
	_, err := e.b.Submit(context.Background(), alice, resID, spec, "")
	if pe := wantStatus(t, err, http.StatusUnprocessableEntity); len(pe.InvalidParams) != 1 || pe.InvalidParams[0].Name != "attributes.account" {
		t.Errorf("problem %+v does not name attributes.account", pe)
	}
}

// Without Options.Projects the only project is the one the caller's token
// names; a failure to read the projects is a 503, and a spec without an
// account never asks for them.
func TestAccountSources(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	e.opt.Projects = nil
	b := e.restart(t)
	spec := echoSpec("x")
	spec.Attributes.Account = ptr("amsc-alice")
	_, err := b.Submit(ctx, alice, resID, spec, "")
	_ = wantStatus(t, err, http.StatusUnprocessableEntity)
	withProject := alice
	withProject.Project = "amsc-alice"
	if _, err := b.Submit(ctx, withProject, resID, spec, ""); err != nil {
		t.Errorf("the token's project: %v", err)
	}

	calls := 0
	e.opt.Projects = func(context.Context, principal.Principal) ([]string, error) {
		calls++
		return nil, errors.New("map unreadable")
	}
	b = e.restart(t)
	_, err = b.Submit(ctx, alice, resID, spec, "")
	_ = wantStatus(t, err, http.StatusServiceUnavailable)
	spec.Attributes.Account = nil
	if _, err := b.Submit(ctx, alice, resID, spec, ""); err != nil {
		t.Errorf("no account: %v", err)
	}
	if calls != 1 {
		t.Errorf("Projects called %d times, want 1", calls)
	}
}
