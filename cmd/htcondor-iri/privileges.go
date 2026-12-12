package main

import (
	"context"
	"fmt"

	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/internal/privdrop"
	"github.com/bbockelm/htcondor-iri/internal/safefs"
)

// dropTarget returns the account a server started as root runs as
// (IRI_SERVICE_USER: condor co-located), and whether it switches at all:
// not when IRI_DROP_PRIVILEGES is false, off Linux, or when it is not
// root.
//
// The switch is golang-htcondor's daemon package's, as for HTCondor's own
// daemons: effective uid and gid become the account's, root stays the
// saved uid, and a thread raises itself to root only to open a root-only
// file or to start a child as the account (internal/privdrop).
func dropTarget(ctx context.Context, cfg *config.Config) (privdrop.Identity, bool, error) {
	if !privdrop.Applies(cfg.DropPrivileges) {
		return privdrop.Identity{}, false, nil
	}
	id, err := privdrop.Lookup(ctx, cfg.ServiceUser)
	if err != nil {
		return privdrop.Identity{}, false, fmt.Errorf("IRI_SERVICE_USER: %w", err)
	}
	return id, true, nil
}

// prepareDir makes dir, which holds a file the server writes, rotates or
// replaces once it runs as o (IRI_LOG, IRI_AUDIT_LOG, IRI_ADDRESS_FILE),
// usable by o: it creates a missing dir (whose parent must exist) and
// gives it to o, and refuses a symbolic link or a directory o neither owns
// nor may write in.
func prepareDir(knob, dir string, o safefs.Owner) error {
	if err := safefs.EnsureDir(dir, 0o755, o); err != nil {
		return fmt.Errorf("%s: %w; use a directory the server's account (IRI_SERVICE_USER) owns", knob, err)
	}
	return nil
}
