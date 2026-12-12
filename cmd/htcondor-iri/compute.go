package main

import (
	"log/slog"
	"os/user"

	"github.com/bbockelm/htcondor-iri/backend/apcompute"
	"github.com/bbockelm/htcondor-iri/backend/jobspec"
	"github.com/bbockelm/htcondor-iri/condor"
	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/iri"
)

// buildCompute returns the deployment's iri.Compute over the shared
// schedd connection, or nil when it serves none (no compute resource, or
// a mode whose backend is not built yet). An AP with a compute resource
// and no schedd connection does not start.
func buildCompute(cfg *config.Config, conn *conditionalConn, log *slog.Logger) (iri.Compute, error) {
	if len(cfg.Compute) == 0 {
		return nil, nil
	}
	if cfg.Backend != config.BackendAP {
		log.Warn("no compute backend for this mode yet; compute operations answer 501", "backend", cfg.Backend)
		return nil, nil
	}
	if conn.err != nil {
		return nil, conn.err
	}
	return newAPCompute(cfg, conn.c, log)
}

// newAPCompute is the AP backend over conn.
func newAPCompute(cfg *config.Config, conn *condor.Conn, log *slog.Logger) (iri.Compute, error) {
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
		IdempotencyHistoryWindow: cfg.IdempotencyHistoryWindow,
		RecentWindow:             cfg.Jobs.RecentWindow,
		Logger:                   log,
	})
}
