package main

import (
	"errors"
	"fmt"
	"log/slog"

	"github.com/bbockelm/htcondor-iri/backend/cecompute"
	"github.com/bbockelm/htcondor-iri/backend/tasks"
	"github.com/bbockelm/htcondor-iri/internal/config"
)

// buildCECompute wires the CE-mode Compute backend: the CE schedd and its
// htcondordb mirror through conn, and the route check: co-located,
// condor_ce_job_router_info run on this host; off-host, a route-check job
// on the CE. Off-host the CE's accounts are not this host's, so a job
// must name its directory.
func buildCECompute(cfg *config.Config, conn *conditionalConn, log *slog.Logger) (*cecompute.Compute, error) {
	if conn.err != nil {
		return nil, conn.err
	}
	uidDomain, _ := cfg.Param("UID_DOMAIN")
	if uidDomain == "" {
		return nil, errors.New("UID_DOMAIN is not set")
	}
	if conn.c.Mirror() == nil {
		return nil, errors.New("CE mode needs htcondordb: set COLLECTOR_HOST or IRI_HTCONDORDB_ADDRESS")
	}
	var res []cecompute.Resource
	for _, cr := range cfg.Compute {
		res = append(res, cecompute.Resource{ID: cr.ID, Queue: cr.Queue})
	}
	var roots []string
	for _, fs := range cfg.Filesystems {
		roots = append(roots, fs.Root)
	}
	var routes cecompute.RouteChecker = &cecompute.ExecRouteChecker{Command: cfg.CE.RouterInfo}
	var home func(string) (string, error)
	if cfg.Topology == config.TopologyRemote {
		routes = &cecompute.TaskRouteChecker{
			Queue:      tasks.NewCondorQueue(conn.c, log),
			Executable: cfg.Tasks.Executable,
			Logger:     log,
		}
		home = func(string) (string, error) { return "", errors.New("off-host: no home directories") }
	}
	log.Info("CE compute backend", "resources", len(res), "exclusive", cfg.CE.Exclusive, "multinode", cfg.CE.MultiNode,
		"topology", cfg.Topology)
	c, err := cecompute.New(cecompute.Options{
		Resources:        res,
		Roots:            roots,
		UIDDomain:        uidDomain,
		Exclusive:        cfg.CE.Exclusive,
		MultiNode:        cfg.CE.MultiNode,
		CustomAttributes: cfg.Jobs.CustomAttributes,
		RecentWindow:     cfg.Jobs.RecentWindow,
		Schedd:           cecompute.ConnSchedd{Conn: conn.c},
		Mirror:           cecompute.ConnMirror{Conn: conn.c},
		Routes:           routes,
		HomeDir:          home,
		HistoryWindow:    cfg.IdempotencyHistoryWindow,
		Logger:           log,
	})
	if err != nil {
		return nil, fmt.Errorf("CE compute: %w", err)
	}
	return c, nil
}
