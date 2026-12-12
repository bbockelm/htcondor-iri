package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"syscall"

	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/internal/privdrop"
)

// dropTarget returns the account a server started as root on Linux (by
// condor_master) becomes once it has read what needs root, and whether it
// gives up root at all: not when IRI_DROP_PRIVILEGES is false, off Linux,
// or when it is not root.
//
// golang-htcondor's daemon package drops privileges too, but not in a way
// that fits: daemon.New changes only the effective ids, to the condor
// account (CONDOR_IDS), keeping root as the saved id so a thread can
// raise itself again to read a credential, and it does so before the
// caller has read anything. This server reads the signing key, the TLS key
// pair and, off-host, the issuer keystore's key-encryption keys, and binds
// its listeners first, then changes real, effective and saved ids to
// IRI_SERVICE_USER for good (internal/privdrop), and only then builds the
// daemon, which then finds nothing to drop.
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

// dropPrivileges makes the process id for good. What needed root has been
// read before: the signing key, the TLS key pair, the listeners; off-host,
// the issuer keystore has been given to id. After the drop, files the
// server re-reads (the OIDC mapfile, the mapping service's token file, the
// AmSC project map, the account project map, on change and on
// condor_reconfig) must be readable by id,
// and a replaced signing key or TLS key takes effect only on restart.
func dropPrivileges(id privdrop.Identity, log *slog.Logger) error {
	if err := privdrop.To(id); err != nil {
		return err
	}
	log.Info("gave up root", "user", id.Name, "uid", id.UID, "gid", id.GID)
	return nil
}

// prepareDir makes dir, which holds a file the server writes and rotates
// after it becomes id (IRI_LOG, IRI_AUDIT_LOG), usable by id: it creates
// a missing dir owned by id, and refuses one id cannot write, since
// rotating renames files in it.
func prepareDir(knob, dir string, id privdrop.Identity) error {
	fi, err := os.Stat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("%s: %w", knob, err)
		}
		if err := os.Chown(dir, id.UID, id.GID); err != nil {
			return fmt.Errorf("%s: %w", knob, err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("%s: %w", knob, err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s: %s is not a directory", knob, dir)
	}
	if !writableBy(fi, id) {
		return fmt.Errorf("%s: the directory %s is not writable by %s (uid %d), which the server runs as and which writes and rotates the file there; "+
			"use a directory %s owns, such as %s", knob, dir, id.Name, id.UID, id.Name, filepath.Join(dir, "iri"))
	}
	return nil
}

// prepareFile lets id write path (the address file) after the drop: when
// id cannot write path's directory, it creates path, if missing, and gives
// it to id.
func prepareFile(path string, id privdrop.Identity) error {
	dir := filepath.Dir(path)
	if fi, err := os.Stat(dir); err != nil || writableBy(fi, id) {
		return nil
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE, 0o644) //nolint:gosec // G302,G304: the configured address file, world-readable as HTCondor's are
	if err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Chown(path, id.UID, id.GID)
}

// writableBy reports whether the mode bits of fi let id write it.
func writableBy(fi fs.FileInfo, id privdrop.Identity) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	perm := fi.Mode().Perm()
	switch {
	case int(st.Uid) == id.UID:
		return perm&0o200 != 0
	case int(st.Gid) == id.GID:
		return perm&0o020 != 0
	}
	return perm&0o002 != 0
}
