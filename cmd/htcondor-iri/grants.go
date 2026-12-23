package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	htcconfig "github.com/htcondor/golang-htcondor/config"

	"github.com/bbockelm/htcondor-iri/condor"
	"github.com/bbockelm/htcondor-iri/grant"
	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/internal/privdrop"
	"github.com/bbockelm/htcondor-iri/store"
)

// serviceTokenDir is the server's own IDTOKEN in this host's token
// directory, for IRI_USER_CREDENTIALS = htcondor-api.
func serviceTokenDir(cfg *config.Config) (*condor.TokenDir, error) {
	hc, ok := cfg.Params().(*htcconfig.Config)
	if !ok || hc == nil {
		return nil, errors.New("the configuration was not read from HTCondor configuration files")
	}
	return condor.TokenDirFromConfig(hc, cfg.ServiceUser)
}

// remoteGrants sets up the REMOTE topology's credentials with
// IRI_USER_CREDENTIALS = htcondor-api: the users' grants, sealed with the
// keystore in IRI_STATE_DIR (created, with this host's signing key, when
// missing), and the server's own IDTOKEN from the token directory. It
// returns the credentials and the sealer for their store.
func remoteGrants(ctx context.Context, cfg *config.Config, log *slog.Logger) (*grant.Credentials, grant.Sealer, error) {
	hostKey, err := ensureHostSigningKey(ctx, cfg)
	if err != nil {
		return nil, nil, err
	}
	if hostKey != "" {
		log.Warn("generated this host's signing key, which seals the users' grants; back it up", "path", hostKey)
	}
	ks, err := openKeystore(ctx, cfg)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = ks.Close() }()
	if privdrop.Applies(cfg.DropPrivileges) {
		id, err := privdrop.Lookup(ctx, cfg.ServiceUser)
		if err == nil {
			err = ks.Chown(id.UID, id.GID)
		}
		if err != nil {
			return nil, nil, err
		}
	}
	sealer, err := ks.Sealer(grant.SealerLabel)
	if err != nil {
		return nil, nil, err
	}
	dir, err := serviceTokenDir(cfg)
	if err != nil {
		return nil, nil, err
	}
	if _, err := dir.Token(ctx); err != nil {
		log.Error("the server's own IDTOKEN cannot be read; it acts as its own account only once one is installed", "error", err)
	} else {
		log.Info("the server's own IDTOKEN", "directory", dir.Dir, "subject", dir.Subject)
	}
	creds := grant.New(grant.Options{Service: dir.Token, ServiceUser: cfg.ServiceUser, Logger: log})
	return creds, sealer, nil
}

// grantDB is where the users' grants are kept: htcondordb's identity links
// table, or memory with IRI_IDENTITY_STORE = memory.
func grantDB(cfg *config.Config, conn *conditionalConn) (grant.DB, error) {
	if cfg.Links.Store == config.IdentityStoreMemory {
		return store.NewMemory(), nil
	}
	if conn == nil || conn.err != nil || conn.c == nil || conn.c.Mirror() == nil {
		why := "no htcondordb is configured (COLLECTOR_HOST or IRI_HTCONDORDB_ADDRESS)"
		if conn != nil && conn.err != nil {
			why = conn.err.Error()
		}
		return nil, fmt.Errorf("the users' htcondor-api grants need htcondordb: %s; IRI_IDENTITY_STORE = memory keeps them in memory, for demos and tests", why)
	}
	return store.Mirror{Locator: conn.c.Mirror(), Gate: conn.c.MirrorGate()}, nil
}

// grantIssuer is the issuer of the htcondor_api provider browsers log in
// through, for the audit journal.
func grantIssuer(cfg *config.Config) string {
	for _, ap := range cfg.AuthProviders {
		if strings.EqualFold(ap.Name, cfg.Web.Provider) {
			return ap.Issuer
		}
	}
	return ""
}

// commandCredentials are a command's credentials toward the schedd in the
// REMOTE topology: the SciTokens issuer's, from its keystore, or with
// IRI_USER_CREDENTIALS = htcondor-api the server's own IDTOKEN alone (the
// users' grants are the running server's). The function returned
// releases them.
func commandCredentials(ctx context.Context, cfg *config.Config) (condor.Credentials, func(), error) {
	if cfg.GrantsFromHTCondorAPI() {
		dir, err := serviceTokenDir(cfg)
		if err != nil {
			return nil, nil, err
		}
		return condor.ServiceTokenOnly{Source: dir}, func() {}, nil
	}
	ks, err := openKeystore(ctx, cfg)
	if err != nil {
		return nil, nil, err
	}
	iss, err := newIssuer(cfg, ks)
	if err != nil {
		_ = ks.Close()
		return nil, nil, err
	}
	return iss, func() { _ = ks.Close() }, nil
}

// userCredentialsLine describes, for `config check`, how the server acts
// as each user off-host.
func userCredentialsLine(cfg *config.Config) string {
	if cfg.GrantsFromHTCondorAPI() {
		return "htcondor-api (IDTOKENs from login grants; the schedd needs no CERTIFICATE_MAPFILE line)"
	}
	return "issuer (SciTokens from " + cfg.Issuer.URL + ")"
}
