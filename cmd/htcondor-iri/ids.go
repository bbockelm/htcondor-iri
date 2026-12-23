package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/bbockelm/htcondor-iri/condor"
	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/internal/idguard"
	"github.com/bbockelm/htcondor-iri/internal/privdrop"
	"github.com/bbockelm/htcondor-iri/internal/safefs"
	"github.com/bbockelm/htcondor-iri/store"
	"github.com/bbockelm/htcondor-iri/store/keystore"
)

// stateOwner is the account IRI_STATE_DIR and ids.json belong to: the
// service account when root gives them to it (the server before it
// gives up root, or a command run as root), else the process's own.
func stateOwner(ctx context.Context, cfg *config.Config) (safefs.Owner, error) {
	if !privdrop.Applies(cfg.DropPrivileges) {
		return safefs.Process(), nil
	}
	id, err := privdrop.Lookup(ctx, cfg.ServiceUser)
	if err != nil {
		return safefs.Owner{}, fmt.Errorf("IRI_SERVICE_USER: %w", err)
	}
	return safefs.Owner{UID: id.UID, GID: id.GID, Chown: true}, nil
}

// resolveIDs gives cfg the ids in effect, adding to ids.json those it
// does not hold yet, and leaves IRI_STATE_DIR, the file and its lock file
// with o, so the server and its commands keep reading and writing them
// as the service account.
func resolveIDs(cfg *config.Config, o safefs.Owner) error {
	if err := safefs.EnsureDir(cfg.StateDir, 0o700, o); err != nil {
		return fmt.Errorf("IRI_STATE_DIR: %w", err)
	}
	if err := cfg.ResolveIDs(true); err != nil {
		return err
	}
	if o.Chown {
		if err := safefs.ChownFiles(cfg.StateDir, o, config.IDsFileName, config.IDsFileName+".lock"); err != nil {
			return fmt.Errorf("resource ids: %w", err)
		}
	}
	return nil
}

// loadConfigIDs is loadConfig for a command that reads or stores
// resource ids: the ids are the server's, from the same ids.json and
// overrides.
func loadConfigIDs(file string) (*config.Config, error) {
	cfg, err := loadConfig(file)
	if err != nil {
		return nil, err
	}
	o, err := stateOwner(context.Background(), cfg)
	if err != nil {
		return nil, err
	}
	if err := resolveIDs(cfg, o); err != nil {
		return nil, err
	}
	return cfg, nil
}

// logIDs logs the ids this process added to ids.json, and the overrides.
func logIDs(cfg *config.Config, log *slog.Logger) {
	for _, e := range cfg.IDs {
		switch e.Source {
		case config.IDSeeded:
			log.Info("resource id saved", "key", e.Key, "id", e.ID, "file", cfg.IDsPath())
		case config.IDOverride:
			log.Debug("resource id set by its knob", "key", e.Key, "id", e.ID, "knob", e.Knob())
		}
	}
}

// guardSources reaches htcondordb as the server's identity, for the
// records that name resource ids. Off-host it needs the issuer's
// keystore, which it opens only if it exists, or, with
// IRI_USER_CREDENTIALS = htcondor-api, the service token. It is replaced
// in tests.
var guardSources = func(ctx context.Context, cfg *config.Config) (idguard.Sources, error) {
	var remote condor.Credentials
	if cfg.GrantsFromHTCondorAPI() {
		c, _, err := commandCredentials(ctx, cfg)
		if err != nil {
			return idguard.Sources{}, err
		}
		remote = c
	} else if cfg.Topology == config.TopologyRemote {
		path := filepath.Join(cfg.StateDir, keystore.FileName)
		if _, err := os.Stat(path); err != nil {
			return idguard.Sources{}, fmt.Errorf("the issuer's keystore: %w", err)
		}
		ks, err := openKeystore(ctx, cfg)
		if err != nil {
			return idguard.Sources{}, err
		}
		iss, err := newIssuer(cfg, ks)
		if err != nil {
			return idguard.Sources{}, err
		}
		remote = iss
	}
	conn, err := condorConn(cfg, remote)
	if err != nil {
		return idguard.Sources{}, err
	}
	if conn.Mirror() == nil {
		return idguard.Sources{}, errors.New("no htcondordb: set COLLECTOR_HOST or IRI_HTCONDORDB_ADDRESS")
	}
	m := store.Mirror{Locator: conn.Mirror(), Gate: conn.MirrorGate()}
	return idguard.Sources{DB: m, Jobs: m}, nil
}

// guardTimeout bounds the reads of the id check.
const guardTimeout = 30 * time.Second

// orphanedIDs compares the ids in effect with those the stored incidents,
// events, status overrides, jobs and filesystem tasks name, and returns
// the ids no configured resource has, each with its fix.
func orphanedIDs(ctx context.Context, cfg *config.Config) ([]idguard.Orphan, error) {
	ctx, cancel := context.WithTimeout(ctx, guardTimeout)
	defer cancel()
	src, err := guardSources(ctx, cfg)
	if err != nil {
		return nil, err
	}
	stored, err := config.IDStore{Path: cfg.IDsPath()}.Read()
	if err != nil {
		return nil, err
	}
	refs, err := idguard.Collect(ctx, src)
	orphans := idguard.Find(cfg, stored, refs)
	idguard.Sort(orphans)
	return orphans, err
}

// idSource says where an id in effect comes from, for config check.
func idSource(e config.IDEntry) string {
	switch e.Source {
	case config.IDOverride:
		return e.Knob()
	case config.IDFile, config.IDSeeded:
		return config.IDsFileName
	}
	if e.ID == "" {
		return "not saved yet; a new random id"
	}
	return "derived; not saved yet"
}
