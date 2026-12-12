package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	htcconfig "github.com/htcondor/golang-htcondor/config"

	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/internal/privdrop"
	"github.com/bbockelm/htcondor-iri/store/keystore"
)

// hostKeyName is the signing key ensureHostSigningKey creates, the name
// HTCondor gives the key its collector creates.
const hostKeyName = "POOL"

// ensureHostSigningKey creates $(SEC_PASSWORD_DIRECTORY)/POOL, the
// off-host server's own signing key that seals the issuer keystore, when
// the directory holds no signing key and there is no keystore yet. It
// writes the key as HTCondor's collector writes POOL: 64 random bytes in
// HTCondor's scrambled form, mode 0600, never replacing a file. A server
// that gives up root gives the key to IRI_SERVICE_USER.
//
// It returns the key's path when it created one. With a keystore and no
// signing key it creates nothing: the keystore can be opened only with the
// key it was sealed with.
func ensureHostSigningKey(ctx context.Context, cfg *config.Config) (string, error) {
	hc, ok := cfg.Params().(*htcconfig.Config)
	if !ok {
		return "", errors.New("the configuration was not read from HTCondor configuration files")
	}
	dir, _ := cfg.Param("SEC_PASSWORD_DIRECTORY")
	if dir == "" {
		return "", errors.New("SEC_PASSWORD_DIRECTORY is not set: the issuer's keys are sealed with a signing key there")
	}
	keks, err := keystore.SigningKEKs(hc)
	if err != nil {
		return "", err
	}
	if len(keks) > 0 {
		return "", nil
	}
	store := filepath.Join(cfg.StateDir, keystore.FileName)
	if _, err := os.Stat(store); err == nil {
		return "", fmt.Errorf("the keystore %s exists but SEC_PASSWORD_DIRECTORY (%s) holds no readable signing key: "+
			"restore the key it was sealed with", store, dir)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("keystore: %w", err)
	}

	var owner *privdrop.Identity
	if privdrop.Applies(cfg.DropPrivileges) {
		id, err := privdrop.Lookup(ctx, cfg.ServiceUser)
		if err != nil {
			return "", err
		}
		owner = &id
	}
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", fmt.Errorf("SEC_PASSWORD_DIRECTORY: %w", err)
		}
		if owner != nil {
			if err := os.Chown(dir, owner.UID, owner.GID); err != nil {
				return "", fmt.Errorf("SEC_PASSWORD_DIRECTORY: %w", err)
			}
		}
	}
	path := filepath.Join(dir, hostKeyName)
	if err := writeSigningKey(path, owner); err != nil {
		return "", fmt.Errorf("creating the signing key %s: %w", path, err)
	}
	return path, nil
}

// writeSigningKey creates path, failing if it exists, with a new random
// key in HTCondor's on-disk form.
func writeSigningKey(path string, owner *privdrop.Identity) (err error) {
	key := make([]byte, 64)
	if _, err := rand.Read(key); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			_ = os.Remove(path)
		}
	}()
	if owner != nil {
		if err := f.Chown(owner.UID, owner.GID); err != nil {
			return err
		}
	}
	if _, err := f.Write(scrambleSigningKey(key)); err != nil {
		return err
	}
	return f.Sync()
}

// scrambleSigningKey is HTCondor's on-disk form of a signing key: each
// byte XORed with the repeating mask 0xDEADBEEF. Readers unscramble it.
func scrambleSigningKey(key []byte) []byte {
	mask := [...]byte{0xDE, 0xAD, 0xBE, 0xEF}
	out := make([]byte, len(key))
	for i, b := range key {
		out[i] = b ^ mask[i%len(mask)]
	}
	return out
}
