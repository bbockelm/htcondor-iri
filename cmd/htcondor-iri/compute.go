package main

import (
	"errors"
	"fmt"
	"log/slog"
	"os/user"

	htcconfig "github.com/htcondor/golang-htcondor/config"

	"github.com/bbockelm/htcondor-iri/backend/apcompute"
	"github.com/bbockelm/htcondor-iri/backend/jobspec"
	"github.com/bbockelm/htcondor-iri/condor"
	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/iri"
)

// remoteCredentials builds the REMOTE topology's credentials (the
// server's SciTokens issuer). Until it is set, a REMOTE deployment serves
// no compute operations.
var remoteCredentials func(cfg *config.Config, htc *htcconfig.Config) (condor.Credentials, error)

// buildCompute returns the deployment's iri.Compute, or nil when it
// serves none (no compute resource, or a backend built elsewhere).
func buildCompute(cfg *config.Config, log *slog.Logger) (iri.Compute, error) {
	if len(cfg.Compute) == 0 {
		return nil, nil
	}
	if cfg.Backend != config.BackendAP {
		log.Warn("no compute backend for this mode yet; compute operations answer 501", "backend", cfg.Backend)
		return nil, nil
	}
	htc, ok := cfg.Params().(*htcconfig.Config)
	if !ok {
		return nil, errors.New("compute needs the HTCondor configuration")
	}
	creds, err := credentials(cfg, htc)
	if err != nil {
		return nil, err
	}
	conn, err := condor.New(condor.Options{
		Config:            htc,
		Credentials:       creds,
		ScheddName:        cfg.ScheddName,
		ScheddAddress:     cfg.ScheddAddress,
		HTCondorDBAddress: cfg.HTCondorDBAddress,
	})
	if err != nil {
		return nil, err
	}
	return newAPCompute(cfg, conn, log)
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

// credentials are the tokens the server presents to the schedd and
// htcondordb: co-located, IDTOKENs signed with this host's pool key, for
// the mapped user and for IRI_SERVICE_USER (default: the process's own
// account).
func credentials(cfg *config.Config, htc *htcconfig.Config) (condor.Credentials, error) {
	if cfg.Topology == config.TopologyRemote {
		if remoteCredentials == nil {
			return nil, errors.New("the REMOTE topology's credentials are not available in this build")
		}
		return remoteCredentials(cfg, htc)
	}
	svc := cfg.ServiceUser
	if svc == "" {
		u, err := user.Current()
		if err != nil {
			return nil, fmt.Errorf("IRI_SERVICE_USER is not set and the process's account is unknown: %w", err)
		}
		svc = u.Username
	}
	return condor.IDTokensFromConfig(htc, svc)
}
