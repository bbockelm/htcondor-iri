package main

import (
	"context"
	"log/slog"
	"os/user"

	"github.com/bbockelm/htcondor-iri/account/allocation"
	"github.com/bbockelm/htcondor-iri/backend/apcompute"
	"github.com/bbockelm/htcondor-iri/backend/jobspec"
	"github.com/bbockelm/htcondor-iri/condor"
	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/iri"
	"github.com/bbockelm/htcondor-iri/principal"
)

// buildCompute returns the deployment's iri.Compute over the shared
// schedd connection, or nil when it serves none (no compute resource, or
// a mode whose backend is not built yet). An AP with a compute resource
// and no schedd connection does not start. On an AP, a job's attributes.account
// must be one of the caller's projects in account (nil: the one their
// token names).
func buildCompute(cfg *config.Config, conn *conditionalConn, account iri.Account, log *slog.Logger) (iri.Compute, error) {
	if len(cfg.Compute) == 0 {
		return nil, nil
	}
	if cfg.Backend == config.BackendCE {
		return buildCECompute(cfg, conn, log)
	}
	if conn.err != nil {
		return nil, conn.err
	}
	return newAPCompute(cfg, conn.c, accountProjects(account), allocationCheck(account), log)
}

// allocationCheck is the account source's submit-time allocation check,
// or nil when it has none.
func allocationCheck(a iri.Account) func(context.Context, allocation.Request) (allocation.Decision, error) {
	type checker interface{ AllocationChecker() *allocation.Checker }
	if c, ok := a.(checker); ok {
		return c.AllocationChecker().Check
	}
	return nil
}

// accountProjects is the account source's list of a caller's projects,
// for the attributes.account check: its ProjectNames when it has them
// (they read no jobs), else the ids of its Projects. nil for no source.
func accountProjects(a iri.Account) func(context.Context, principal.Principal) ([]string, error) {
	type namer interface {
		ProjectNames(context.Context, principal.Principal) ([]string, error)
	}
	if n, ok := a.(namer); ok {
		return n.ProjectNames
	}
	if a == nil {
		return nil
	}
	return func(ctx context.Context, p principal.Principal) ([]string, error) {
		ps, err := a.Projects(ctx, p)
		if err != nil {
			return nil, err
		}
		ids := make([]string, 0, len(ps))
		for _, pr := range ps {
			ids = append(ids, pr.Id)
		}
		return ids, nil
	}
}

// newAPCompute is the AP backend over conn.
func newAPCompute(cfg *config.Config, conn *condor.Conn, projects func(context.Context, principal.Principal) ([]string, error),
	check func(context.Context, allocation.Request) (allocation.Decision, error), log *slog.Logger) (iri.Compute, error) {
	schedd, mirror := apcompute.FromConn(conn)
	if mirror == nil {
		log.Warn("no htcondordb mirror: job reads go to the schedd and requests with an Idempotency-Key are refused")
	}
	cr := cfg.Compute[0]
	roots := make([]string, 0, len(cfg.Filesystems))
	for _, fs := range cfg.Filesystems {
		roots = append(roots, fs.Root)
	}
	var home func(string) (string, error)
	if cfg.Topology == config.TopologyColocated {
		// The accounts are this host's; a job with no directory starts
		// in its owner's home.
		home = func(name string) (string, error) {
			u, err := user.Lookup(name)
			if err != nil {
				return "", err
			}
			return u.HomeDir, nil
		}
	}
	return apcompute.New(apcompute.Options{
		ResourceID: cr.ID,
		Schedd:     schedd,
		Mirror:     mirror,
		AsUser:     conn.AsUser,
		Translate: jobspec.Options{
			Roots:            roots,
			HomeDir:          home,
			QueueNames:       cr.QueueNames(),
			AccountAttribute: cfg.AccountAttribute,
			Exclusive:        cfg.Jobs.APExclusive,
			CustomAttributes: cfg.Jobs.CustomAttributes,
		},
		Projects:                 projects,
		Allocation:               check,
		AllocationMode:           cfg.Allocations.Enforcement,
		IdempotencyHistoryWindow: cfg.IdempotencyHistoryWindow,
		RecentWindow:             cfg.Jobs.RecentWindow,
		Logger:                   log,
	})
}
