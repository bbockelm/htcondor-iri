package main

import (
	"errors"
	"fmt"
	"log/slog"
	"os/user"

	htcconfig "github.com/htcondor/golang-htcondor/config"

	"github.com/bbockelm/htcondor-iri/backend/cecompute"
	"github.com/bbockelm/htcondor-iri/condor"
	"github.com/bbockelm/htcondor-iri/internal/config"
)

// buildCECompute wires the CE-mode Compute backend: IDTOKENs minted with
// the CE's signing key, the CE schedd and its htcondordb mirror, and
// condor_ce_job_router_info run on this host for route checks.
func buildCECompute(cfg *config.Config, log *slog.Logger) (*cecompute.Compute, error) {
	if cfg.Topology != config.TopologyColocated {
		return nil, errors.New("CE mode runs co-located only so far: the off-host route check and SciTokens are not implemented")
	}
	hcfg, ok := cfg.Params().(*htcconfig.Config)
	if !ok {
		return nil, errors.New("CE mode needs the HTCondor configuration itself")
	}
	svc, _ := cfg.Param("IRI_SERVICE_USER")
	if svc == "" {
		u, err := user.Current()
		if err != nil {
			return nil, fmt.Errorf("IRI_SERVICE_USER is not set and the process's own account is unknown: %w", err)
		}
		svc = u.Username
	}
	creds, err := condor.IDTokensFromConfig(hcfg, svc)
	if err != nil {
		return nil, err
	}
	conn, err := condor.New(condor.Options{
		Config:            hcfg,
		Credentials:       creds,
		ScheddName:        cfg.ScheddName,
		ScheddAddress:     cfg.ScheddAddress,
		HTCondorDBAddress: cfg.HTCondorDBAddress,
	})
	if err != nil {
		return nil, err
	}
	var res []cecompute.Resource
	for _, cr := range cfg.Compute {
		res = append(res, cecompute.Resource{ID: cr.ID, Queue: cr.Queue})
	}
	var roots []string
	for _, fs := range cfg.Filesystems {
		roots = append(roots, fs.Root)
	}
	log.Info("CE compute backend", "resources", len(res), "service_user", svc,
		"exclusive", cfg.CE.Exclusive, "multinode", cfg.CE.MultiNode)
	return cecompute.New(cecompute.Options{
		Resources:     res,
		Roots:         roots,
		UIDDomain:     creds.UIDDomain,
		Exclusive:     cfg.CE.Exclusive,
		MultiNode:     cfg.CE.MultiNode,
		Schedd:        cecompute.ConnSchedd{Conn: conn},
		Mirror:        cecompute.ConnMirror{Conn: conn},
		Routes:        &cecompute.ExecRouteChecker{Command: cfg.CE.RouterInfo},
		HistoryWindow: cfg.IdempotencyHistoryWindow,
		Logger:        log,
	})
}
