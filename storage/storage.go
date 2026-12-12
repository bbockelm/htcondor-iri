// Package storage is the deployment's iri.Storage: the storage location
// each filesystem resource gives a user, and its access endpoints.
//
// A filesystem resource has one storage location per user: its USER_PATH
// with %u replaced by the caller's local account (by default <root>/<user>
// for a home filesystem and the root itself otherwise). The access it
// reports is what the filesystem resource offers the caller through IRI's
// filesystem operations, read, write and traverse; the kernel still decides
// per file, since every operation runs as the caller.
//
// Access endpoints are empty: IRI's AccessProtocol has globus, xrootd and
// s3, and the data services beside an HTCondor AP (Pelican's HTTPS access
// among them) are none of these. A Pelican federation is advertised as a
// service:dtn resource instead (IRI_PELICAN_FEDERATION_URL).
package storage

import (
	"context"
	"strings"

	"github.com/bbockelm/htcondor-iri/api"
	"github.com/bbockelm/htcondor-iri/iri"
	"github.com/bbockelm/htcondor-iri/principal"
)

// Filesystem is one filesystem resource.
type Filesystem struct {
	ID          string
	LogicalName string
	// UserPath is the location a user is given; %u is the local user.
	UserPath string
	// Type labels the underlying filesystem; "" when not configured.
	Type string
	// PurgeDays is the purge policy in days; 0 for none.
	PurgeDays int
}

// Service implements iri.Storage.
type Service struct {
	fs map[string]Filesystem
}

var _ iri.Storage = (*Service)(nil)

// New returns a Service over the filesystem resources.
func New(fss []Filesystem) *Service {
	s := &Service{fs: map[string]Filesystem{}}
	for _, f := range fss {
		s.fs[f.ID] = f
	}
	return s
}

// Locations implements iri.Storage. The project, allocation and intent
// parameters do not change the answer: a filesystem resource gives a user
// one location whatever it is used for.
func (s *Service) Locations(_ context.Context, p principal.Principal, resourceID string, params api.GetStorageLocationsParams) ([]api.StorageInstance, error) {
	f, ok := s.fs[resourceID]
	if !ok {
		return nil, iri.NotFound("No filesystem resource %q.", resourceID)
	}
	if params.Logicalpath != nil && string(*params.Logicalpath) != f.LogicalName {
		return []api.StorageInstance{}, nil
	}
	perUser := strings.Contains(f.UserPath, "%u")
	shared := !perUser
	loc := api.StorageInstance{
		Access:      api.AccessPermissions{Read: true, Write: true, Execute: true},
		LogicalName: api.LogicalName(f.LogicalName),
		Path:        strings.ReplaceAll(f.UserPath, "%u", p.LocalUser),
		Shared:      &shared,
	}
	if f.Type != "" {
		t := f.Type
		loc.Filesystem = &t
	}
	if f.PurgeDays > 0 {
		d := f.PurgeDays
		loc.PurgePolicyDays = &d
	}
	return []api.StorageInstance{loc}, nil
}

// AccessEndpoints implements iri.Storage: none (see the package comment).
func (s *Service) AccessEndpoints(_ context.Context, _ principal.Principal, resourceID string, _ api.GetStorageAccessEndpointsParams) ([]api.AccessEndpoint, error) {
	if _, ok := s.fs[resourceID]; !ok {
		return nil, iri.NotFound("No filesystem resource %q.", resourceID)
	}
	return []api.AccessEndpoint{}, nil
}
