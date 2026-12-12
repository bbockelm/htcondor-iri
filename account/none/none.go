// Package none is the iri.Account source for IRI_ACCOUNT_SOURCE = none: no
// capabilities and no allocations. The only project reported is the one
// the caller's token names (an AmSC project context), if any.
package none

import (
	"context"
	"time"

	"github.com/bbockelm/htcondor-iri/api"
	"github.com/bbockelm/htcondor-iri/iri"
	"github.com/bbockelm/htcondor-iri/principal"
)

// Source implements iri.Account.
type Source struct {
	// Started stamps the projects' last_modified.
	Started time.Time
}

var _ iri.Account = Source{}

// Capabilities implements iri.Account: none.
func (Source) Capabilities(context.Context) ([]api.Capability, error) {
	return []api.Capability{}, nil
}

// Projects implements iri.Account.
func (s Source) Projects(_ context.Context, p principal.Principal) ([]api.Project, error) {
	if p.Project == "" {
		return []api.Project{}, nil
	}
	return []api.Project{{
		Id:           p.Project,
		Name:         p.Project,
		Description:  "The project your token names.",
		LastModified: s.Started.UTC().Truncate(time.Second),
		UserIds:      []string{p.LocalUser},
	}}, nil
}

// ProjectAllocations implements iri.Account: a known project has none.
func (Source) ProjectAllocations(_ context.Context, p principal.Principal, projectID string) ([]iri.ProjectAllocation, error) {
	if p.Project == "" || projectID != p.Project {
		return nil, iri.NotFound("No project %q.", projectID)
	}
	return []iri.ProjectAllocation{}, nil
}

// UserAllocations implements iri.Account: there are no project allocations.
func (Source) UserAllocations(_ context.Context, p principal.Principal, projectID, projectAllocationID string) ([]api.UserAllocation, error) {
	if p.Project == "" || projectID != p.Project {
		return nil, iri.NotFound("No project %q.", projectID)
	}
	return nil, iri.NotFound("No project allocation %q.", projectAllocationID)
}
