package main

import (
	"context"
	"log/slog"
	"os"

	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/internal/privdrop"
)

// dropPrivileges makes a server started as root on Linux (by
// condor_master) run as IRI_SERVICE_USER from here on, unless
// IRI_DROP_PRIVILEGES is false. Otherwise it does nothing.
//
// What needed root has been read before: the signing key, the TLS key
// pair, IRI_LOG, the listener; off-host, the issuer keystore has been
// given to IRI_SERVICE_USER. After the drop, files the server re-reads
// while running (the OIDC mapfile, the mapping service's token file, the
// AmSC project map, all reloaded when they change) must be readable by
// IRI_SERVICE_USER, and a replaced signing key or TLS key takes effect
// only on restart; condor_reconfig changes nothing, since the
// configuration is read at start only.
func dropPrivileges(cfg *config.Config, log *slog.Logger) error {
	if !privdrop.Applies(cfg.DropPrivileges) {
		if os.Geteuid() == 0 {
			log.Warn("running as root: IRI_DROP_PRIVILEGES is false or this is not Linux")
		}
		return nil
	}
	id, err := privdrop.Lookup(context.Background(), cfg.ServiceUser)
	if err != nil {
		return err
	}
	if err := privdrop.To(id); err != nil {
		return err
	}
	log.Info("gave up root", "user", id.Name, "uid", id.UID, "gid", id.GID)
	return nil
}
