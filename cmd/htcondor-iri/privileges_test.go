//go:build unix

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bbockelm/htcondor-iri/internal/privdrop"
)

func TestPrepareDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes every directory")
	}
	me := privdrop.Identity{Name: "me", UID: os.Getuid(), GID: os.Getgid()}
	base := t.TempDir()

	missing := filepath.Join(base, "log", "iri")
	if err := prepareDir("IRI_LOG", missing, me); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(missing); err != nil || !fi.IsDir() || !writableBy(fi, me) {
		t.Fatalf("created %v %v", fi, err)
	}

	locked := filepath.Join(base, "locked")
	if err := os.Mkdir(locked, 0o555); err != nil {
		t.Fatal(err)
	}
	err := prepareDir("IRI_LOG", locked, me)
	if err == nil || !strings.Contains(err.Error(), "IRI_LOG") || !strings.Contains(err.Error(), filepath.Join(locked, "iri")) {
		t.Errorf("unwritable directory: %v", err)
	}

	file := filepath.Join(base, "file")
	if err := writeFile(file, ""); err != nil {
		t.Fatal(err)
	}
	if err := prepareDir("IRI_AUDIT_LOG", file, me); err == nil {
		t.Error("a file was accepted as the directory")
	}

	// The address file in a directory the server cannot write is made
	// ahead, owned by the server.
	addr := filepath.Join(locked, ".iri_address")
	if err := os.Chmod(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	other := privdrop.Identity{Name: "other", UID: me.UID + 1, GID: me.GID + 1}
	if err := prepareFile(addr, other); err == nil {
		t.Error("prepareFile gave a file away without root")
	}
	if err := prepareFile(filepath.Join(base, ".iri_address"), me); err != nil {
		t.Errorf("writable directory: %v", err)
	}
	if _, err := os.Stat(filepath.Join(base, ".iri_address")); err == nil {
		t.Error("prepareFile created a file the server can create itself")
	}
}
