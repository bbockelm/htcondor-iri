package selftest

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"testing"

	"github.com/bbockelm/htcondor-iri/internal/idguard"
)

func TestIDChecks(t *testing.T) {
	ctx := context.Background()
	cfg := load(t, knobs("IRI_STATE_DIR", t.TempDir(), "IRI_COMPUTE_RESOURCES", "cluster", "IRI_COMPUTE_cluster_ID", "11111111-2222-4333-8444-555555555555"))
	if err := cfg.ResolveIDs(false); err != nil {
		t.Fatal(err)
	}
	orphan := idguard.Orphan{ID: "22222222-2222-4222-8222-222222222222", Uses: idguard.Uses{Jobs: 3}, Key: "compute/pool",
		Fix: "htcondor-iri resource rename compute/pool compute/cluster"}

	e := noHost(cfg)
	e.Orphans = func(context.Context) ([]idguard.Orphan, error) { return []idguard.Orphan{orphan}, nil }
	r := Run(ctx, e)
	want(t, r, "ids", "file", Pass, "3 ids: 0 from")
	if res := want(t, r, "ids", "references", Warn, orphan.ID+" is named by 3 jobs"); res.Fix != orphan.Fix {
		t.Errorf("fix %q", res.Fix)
	}

	e.Orphans = func(context.Context) ([]idguard.Orphan, error) { return nil, nil }
	want(t, Run(ctx, e), "ids", "references", Pass, "every resource id")
	e.Orphans = func(context.Context) ([]idguard.Orphan, error) { return nil, errors.New("history unreadable") }
	want(t, Run(ctx, e), "ids", "references", Warn, "history unreadable")
	e.Orphans = nil
	want(t, Run(ctx, e), "ids", "references", Skip, "no htcondordb")

	e.IDsErr = fmt.Errorf("resource ids: %w", fs.ErrPermission)
	want(t, Run(ctx, e), "ids", "file", Warn, "permission")
	e.IDsErr = errors.New("resource ids: compute/a and compute/b have the same id")
	want(t, Run(ctx, e), "ids", "file", Fail, "same id")
}
