package storage

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/bbockelm/htcondor-iri/api"
	"github.com/bbockelm/htcondor-iri/iri"
	"github.com/bbockelm/htcondor-iri/principal"
)

func TestLocations(t *testing.T) {
	ctx := context.Background()
	s := New([]Filesystem{
		{ID: "home", LogicalName: "home", UserPath: "/home/%u"},
		{ID: "scratch", LogicalName: "scratch", UserPath: "/scratch", Type: "lustre", PurgeDays: 30},
	})
	alice := principal.Principal{LocalUser: "alice"}

	locs, err := s.Locations(ctx, alice, "home", api.GetStorageLocationsParams{})
	if err != nil || len(locs) != 1 {
		t.Fatalf("home: %v %v", locs, err)
	}
	h := locs[0]
	if h.Path != "/home/alice" || h.LogicalName != api.LogicalNameHome || h.Shared == nil || *h.Shared ||
		h.Filesystem != nil || h.PurgePolicyDays != nil || !h.Access.Read || !h.Access.Write || !h.Access.Execute {
		t.Errorf("home location %+v", h)
	}

	locs, err = s.Locations(ctx, alice, "scratch", api.GetStorageLocationsParams{})
	if err != nil || len(locs) != 1 {
		t.Fatalf("scratch: %v %v", locs, err)
	}
	sc := locs[0]
	if sc.Path != "/scratch" || !*sc.Shared || *sc.Filesystem != "lustre" || *sc.PurgePolicyDays != 30 {
		t.Errorf("scratch location %+v", sc)
	}

	other := api.LogicalNameProject
	if locs, err := s.Locations(ctx, alice, "home", api.GetStorageLocationsParams{Logicalpath: &other}); err != nil || locs == nil || len(locs) != 0 {
		t.Errorf("logicalpath filter: %v %v", locs, err)
	}
	same := api.LogicalNameHome
	if locs, _ := s.Locations(ctx, alice, "home", api.GetStorageLocationsParams{Logicalpath: &same}); len(locs) != 1 {
		t.Errorf("logicalpath home: %v", locs)
	}

	var e *iri.Error
	if _, err := s.Locations(ctx, alice, "nope", api.GetStorageLocationsParams{}); !errors.As(err, &e) || e.Status != http.StatusNotFound {
		t.Errorf("unknown resource: %v", err)
	}
}

func TestAccessEndpoints(t *testing.T) {
	ctx := context.Background()
	s := New([]Filesystem{{ID: "home", LogicalName: "home", UserPath: "/home/%u"}})
	eps, err := s.AccessEndpoints(ctx, principal.Principal{LocalUser: "alice"}, "home", api.GetStorageAccessEndpointsParams{})
	if err != nil || eps == nil || len(eps) != 0 {
		t.Errorf("endpoints %v %v", eps, err)
	}
	var e *iri.Error
	if _, err := s.AccessEndpoints(ctx, principal.Principal{LocalUser: "alice"}, "nope", api.GetStorageAccessEndpointsParams{}); !errors.As(err, &e) || e.Status != http.StatusNotFound {
		t.Errorf("unknown resource: %v", err)
	}
}
