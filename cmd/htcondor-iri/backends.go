package main

import (
	"errors"
	"fmt"
	"log/slog"
	"time"

	htcconfig "github.com/htcondor/golang-htcondor/config"

	htcacct "github.com/bbockelm/htcondor-iri/account/htcondor"
	"github.com/bbockelm/htcondor-iri/account/none"
	slurmacct "github.com/bbockelm/htcondor-iri/account/slurm"
	"github.com/bbockelm/htcondor-iri/backend/memstatus"
	"github.com/bbockelm/htcondor-iri/backend/status"
	"github.com/bbockelm/htcondor-iri/condor"
	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/iri"
	"github.com/bbockelm/htcondor-iri/storage"
	"github.com/bbockelm/htcondor-iri/store"
)

// condorConn connects to the schedd and htcondordb as the server's own
// account. Co-located it mints IDTOKENs with the host's signing key, which
// the process must be able to read.
func condorConn(cfg *config.Config) (*condor.Conn, error) {
	hc, ok := cfg.Params().(*htcconfig.Config)
	if !ok || hc == nil {
		return nil, errors.New("no HTCondor configuration to reach the schedd with")
	}
	var creds condor.Credentials
	switch cfg.Topology {
	case config.TopologyColocated:
		t, err := condor.IDTokensFromConfig(hc, cfg.ServiceUser)
		if err != nil {
			return nil, err
		}
		creds = t
	default:
		return nil, fmt.Errorf("%s topology: no credentials for the schedd yet", cfg.Topology)
	}
	return condor.New(condor.Options{
		Config:            hc,
		Credentials:       creds,
		ScheddName:        cfg.ScheddName,
		ScheddAddress:     cfg.ScheddAddress,
		HTCondorDBAddress: cfg.HTCondorDBAddress,
	})
}

// incidentStore is the htcondordb store of incidents and events.
func incidentStore(conn *condor.Conn) (*store.Store, error) {
	if conn == nil || conn.Mirror() == nil {
		return nil, errors.New("no htcondordb: set COLLECTOR_HOST or IRI_HTCONDORDB_ADDRESS")
	}
	return store.New(store.Mirror{Locator: conn.Mirror()}), nil
}

// buildStatus returns the Status backend. With IRI_STATUS_STORE = memory,
// or when htcondordb cannot be reached, it is the in-memory store with no
// live probes (incidents are then lost on restart and the CLI cannot
// reach them).
func buildStatus(cfg *config.Config, conn *conditionalConn, log *slog.Logger) iri.Status {
	if cfg.StatusStore == config.StatusStoreMemory {
		log.Warn("IRI_STATUS_STORE = memory: incidents and events are kept in memory only")
		return memstatus.New()
	}
	st, err := incidentStore(conn.c)
	if err == nil && conn.err != nil {
		err = conn.err
	}
	if err != nil {
		log.Warn("htcondordb unavailable for incidents and events; keeping them in memory", "error", err)
		return memstatus.New()
	}
	var resources []status.Resource
	for _, c := range cfg.Compute {
		resources = append(resources, status.Resource{ID: c.ID, Kind: status.Compute})
	}
	for _, f := range cfg.Filesystems {
		resources = append(resources, status.Resource{ID: f.ID, Kind: status.Filesystem, Root: f.Root})
	}
	if cfg.PelicanFederation != "" {
		resources = append(resources, status.Resource{ID: cfg.PelicanResourceID(), Kind: status.Other})
	}
	opts := status.Options{
		Store:       st,
		Resources:   resources,
		Compute:     status.ScheddProbe(conn.c, cfg.Backend == config.BackendAP),
		IDNamespace: cfg.Facility.ID,
		Logger:      log,
	}
	// Off-host, the server has no view of the roots.
	if cfg.Topology == config.TopologyColocated {
		opts.Filesystem = status.RootProbe()
	}
	s, err := status.New(opts)
	if err != nil {
		log.Warn("status backend refused; keeping incidents in memory", "error", err)
		return memstatus.New()
	}
	return s
}

// buildAccount returns the Account backend for IRI_ACCOUNT_SOURCE, or nil
// (the account group answers 501) for a source not built yet.
func buildAccount(cfg *config.Config, conn *conditionalConn, log *slog.Logger) (iri.Account, error) {
	switch cfg.AccountSource {
	case config.AccountNone:
		return none.Source{Started: time.Now()}, nil
	case config.AccountHTCondor:
		if conn.err != nil {
			return nil, fmt.Errorf("IRI_ACCOUNT_SOURCE = htcondor: %w", conn.err)
		}
		if conn.c.Mirror() == nil {
			return nil, errors.New("IRI_ACCOUNT_SOURCE = htcondor needs htcondordb: set COLLECTOR_HOST or IRI_HTCONDORDB_ADDRESS")
		}
		return htcacct.New(htcacct.Options{
			Mirror:             htcacct.LocatorMirror{Locator: conn.c.Mirror()},
			Attribute:          cfg.AccountAttribute,
			IDNamespace:        cfg.Facility.ID,
			ComputeDescription: computeDescription(cfg),
			CoresPerNode:       cfg.AccountCoresPerNode,
			Allocations:        cfg.AccountAllocations,
			DefaultAllocation:  cfg.AccountDefaultAllocation,
			HistoryLimit:       cfg.AccountHistoryLimit,
		})
	case config.AccountSlurm:
		src := slurmacct.New(slurmacct.Options{IDNamespace: cfg.Facility.ID, ComputeDescription: computeDescription(cfg)})
		if err := src.Check(); err != nil {
			return nil, fmt.Errorf("IRI_ACCOUNT_SOURCE = slurm: %w", err)
		}
		return src, nil
	}
	log.Warn("unknown account source; the account group answers 501", "source", cfg.AccountSource)
	return nil, nil
}

// computeDescription names what the compute capability is time on: the
// one compute resource, when there is one.
func computeDescription(cfg *config.Config) string {
	if len(cfg.Compute) != 1 {
		return ""
	}
	if cfg.Compute[0].Description != "" {
		return cfg.Compute[0].Description
	}
	return cfg.Compute[0].Name
}

// buildStorage returns the Storage backend over the filesystem resources.
func buildStorage(cfg *config.Config) iri.Storage {
	fss := make([]storage.Filesystem, 0, len(cfg.Filesystems))
	for _, f := range cfg.Filesystems {
		fss = append(fss, storage.Filesystem{
			ID:          f.ID,
			LogicalName: f.LogicalName,
			UserPath:    f.UserPath,
			Type:        f.Type,
			PurgeDays:   f.PurgeDays,
		})
	}
	return storage.New(fss)
}

// conditionalConn is a schedd connection, or why there is none.
type conditionalConn struct {
	c   *condor.Conn
	err error
}

func newConditionalConn(cfg *config.Config) *conditionalConn {
	c, err := condorConn(cfg)
	return &conditionalConn{c: c, err: err}
}
