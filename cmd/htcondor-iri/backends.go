package main

import (
	"errors"
	"fmt"
	"log/slog"
	"time"

	htcconfig "github.com/htcondor/golang-htcondor/config"

	htcacct "github.com/bbockelm/htcondor-iri/account/htcondor"
	"github.com/bbockelm/htcondor-iri/account/none"
	"github.com/bbockelm/htcondor-iri/account/projectmap"
	slurmacct "github.com/bbockelm/htcondor-iri/account/slurm"
	"github.com/bbockelm/htcondor-iri/backend/memstatus"
	"github.com/bbockelm/htcondor-iri/backend/status"
	"github.com/bbockelm/htcondor-iri/condor"
	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/internal/metrics"
	"github.com/bbockelm/htcondor-iri/internal/privdrop"
	"github.com/bbockelm/htcondor-iri/iri"
	"github.com/bbockelm/htcondor-iri/storage"
	"github.com/bbockelm/htcondor-iri/store"
)

// condorConn is the one connection to the schedd and htcondordb that every
// backend shares. Co-located it mints IDTOKENs with the host's signing
// key, read into memory before the server gives up root; off-host it presents the
// SciTokens issuer's tokens (remote), which must exist first.
func condorConn(cfg *config.Config, remote condor.Credentials) (*condor.Conn, error) {
	return condorConnWith(cfg, remote, nil)
}

// condorConnWith is condorConn with the user tokens counted by m (nil:
// not counted).
func condorConnWith(cfg *config.Config, remote condor.Credentials, m *metrics.Metrics) (*condor.Conn, error) {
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
		// The key is root's alone; read it while the server still is.
		if privdrop.Applies(cfg.DropPrivileges) {
			if err := t.LoadKey(); err != nil {
				return nil, err
			}
		}
		creds = m.Credentials(t, metrics.TokenIDToken)
	case config.TopologyRemote:
		if remote == nil {
			return nil, errors.New("REMOTE topology: the SciTokens issuer is not set up")
		}
		creds = m.Credentials(remote, metrics.TokenSciToken)
	default:
		return nil, fmt.Errorf("%s topology: no credentials for the schedd", cfg.Topology)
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
	return store.New(store.Mirror{Locator: conn.Mirror(), Gate: conn.MirrorGate()}), nil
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
		var pm htcacct.ProjectMap
		if cfg.AccountProjectMap != "" {
			m, err := projectmap.Load(cfg.AccountProjectMap)
			if err != nil {
				return nil, fmt.Errorf("IRI_ACCOUNT_PROJECT_MAP: %w", err)
			}
			pm = m
		}
		st, mirror, hlog := allocationTables(cfg, conn.c)
		st.Seed = cfg.AccountAllocations
		src, err := htcacct.New(htcacct.Options{
			Mirror:             htcacct.LocatorMirror{Locator: conn.c.Mirror(), Gate: conn.c.MirrorGate()},
			ProjectMap:         pm,
			Attribute:          cfg.AccountAttribute,
			IDNamespace:        cfg.Facility.ID,
			ComputeDescription: computeDescription(cfg),
			Allocations:        st,
			Policy:             cfg.Policy(),
			DefaultAllocation:  cfg.AccountDefaultAllocation,
			HistoryLimit:       cfg.AccountHistoryLimit,
		})
		if err != nil {
			return nil, err
		}
		if err := startReconciler(cfg, conn.c, st, mirror, hlog, conn.m, log); err != nil {
			return nil, err
		}
		return src, nil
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

// conditionalConn is a schedd connection, or why there is none, and the
// metrics the backends built on it count into (nil: none).
type conditionalConn struct {
	c   *condor.Conn
	err error
	m   *metrics.Metrics
}

func newConditionalConn(cfg *config.Config, remote condor.Credentials) *conditionalConn {
	return newConditionalConnWith(cfg, remote, nil)
}

func newConditionalConnWith(cfg *config.Config, remote condor.Credentials, m *metrics.Metrics) *conditionalConn {
	c, err := condorConnWith(cfg, remote, m)
	return &conditionalConn{c: c, err: err, m: m}
}
