package selftest

import (
	"context"
	"errors"
	"io/fs"

	"github.com/bbockelm/htcondor-iri/internal/config"
)

// checkIDs reports where the ids in effect come from, and every id that
// stored records name but no configured resource has.
func checkIDs(ctx context.Context, r *Report, e *Env) {
	const g = "ids"
	cfg := e.Config
	switch {
	case errors.Is(e.IDsErr, fs.ErrPermission):
		r.Warn(g, "file", "run the self-test as root or as "+cfg.ServiceUser, "%v", e.IDsErr)
		return
	case e.IDsErr != nil:
		r.Fail(g, "file", "correct or remove the IRI_*_ID knobs or the entries of "+cfg.IDsPath()+" that the message names", "%v", e.IDsErr)
		return
	}
	n := map[string]int{}
	for _, id := range cfg.IDs {
		n[id.Source]++
	}
	r.Pass(g, "file", "%d ids: %d from %s, %d from IRI_*_ID knobs, %d not saved yet (the server saves them at its start)",
		len(cfg.IDs), n[config.IDFile]+n[config.IDSeeded], cfg.IDsPath(), n[config.IDOverride], n[config.IDUnsaved])
	if e.Orphans == nil {
		r.Skip(g, "references", "no htcondordb connection to read incidents, events and jobs from")
		return
	}
	orphans, err := e.Orphans(ctx)
	for _, o := range orphans {
		r.Warn(g, "references", o.Fix, "%s", o)
	}
	if err != nil {
		r.Warn(g, "references", connFix(cfg), "not every record was read: %v", err)
	} else if len(orphans) == 0 {
		r.Pass(g, "references", "every resource id the stored incidents, events, status overrides, jobs and tasks name is configured")
	}
}
