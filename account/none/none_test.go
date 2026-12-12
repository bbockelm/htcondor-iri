package none

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/bbockelm/htcondor-iri/iri"
	"github.com/bbockelm/htcondor-iri/principal"
)

func isNotFound(err error) bool {
	var e *iri.Error
	return errors.As(err, &e) && e.Status == http.StatusNotFound
}

func TestNone(t *testing.T) {
	ctx := context.Background()
	s := Source{Started: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	if caps, err := s.Capabilities(ctx); err != nil || caps == nil || len(caps) != 0 {
		t.Errorf("capabilities %v %v", caps, err)
	}
	anon := principal.Principal{LocalUser: "alice"}
	if ps, err := s.Projects(ctx, anon); err != nil || ps == nil || len(ps) != 0 {
		t.Errorf("projects without a token project: %v %v", ps, err)
	}
	withProj := principal.Principal{LocalUser: "alice", Project: "p1"}
	ps, err := s.Projects(ctx, withProj)
	if err != nil || len(ps) != 1 || ps[0].Id != "p1" || ps[0].UserIds[0] != "alice" || !ps[0].LastModified.Equal(s.Started) {
		t.Errorf("projects %+v %v", ps, err)
	}
	if pas, err := s.ProjectAllocations(ctx, withProj, "p1"); err != nil || pas == nil || len(pas) != 0 {
		t.Errorf("allocations of the token project: %v %v", pas, err)
	}
	if _, err := s.ProjectAllocations(ctx, withProj, "p2"); !isNotFound(err) {
		t.Errorf("another project: %v", err)
	}
	if _, err := s.ProjectAllocations(ctx, anon, "p1"); !isNotFound(err) {
		t.Errorf("no token project: %v", err)
	}
	if _, err := s.UserAllocations(ctx, withProj, "p1", "a"); !isNotFound(err) {
		t.Errorf("user allocations: %v", err)
	}
	if _, err := s.UserAllocations(ctx, withProj, "p2", "a"); !isNotFound(err) {
		t.Errorf("user allocations of another project: %v", err)
	}
}
