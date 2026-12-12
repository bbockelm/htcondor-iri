//go:build unix

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/internal/privdrop"
	"github.com/bbockelm/htcondor-iri/internal/safefs"
	"github.com/bbockelm/htcondor-iri/webui"
)

func TestPrepareDir(t *testing.T) {
	me := safefs.Process()
	logDir := t.TempDir() // stands in for $(LOG)
	if err := prepareDir("IRI_LOG", filepath.Join(logDir, "iri"), me); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(filepath.Join(logDir, "iri")); err != nil || !fi.IsDir() {
		t.Fatalf("created %v %v", fi, err)
	}

	// A symbolic link where the directory should be is refused, with a hint.
	if err := os.Symlink(t.TempDir(), filepath.Join(logDir, "linked")); err != nil {
		t.Fatal(err)
	}
	err := prepareDir("IRI_AUDIT_LOG", filepath.Join(logDir, "linked"), me)
	if err == nil || !strings.Contains(err.Error(), "IRI_AUDIT_LOG") || !strings.Contains(err.Error(), "IRI_SERVICE_USER") {
		t.Errorf("a linked directory: %v", err)
	}
	// So is a directory another account owns, such as $(LOG) itself.
	other := safefs.Owner{UID: os.Geteuid() + 1, GID: os.Getegid()}
	if err := prepareDir("IRI_ADDRESS_FILE", logDir, other); err == nil || !strings.Contains(err.Error(), "IRI_ADDRESS_FILE") {
		t.Errorf("another account's directory: %v", err)
	}
}

func TestDefaultFiles(t *testing.T) {
	p := params{"LOG": "/var/log/condor"}
	if got := addressFile(p); got != "/var/log/condor/.iri_address" {
		t.Errorf("default address file %q", got)
	}
	p["IRI_ADDRESS_FILE"] = "/run/iri/.iri_address"
	if got := addressFile(p); got != "/run/iri/.iri_address" {
		t.Errorf("configured address file %q", got)
	}
	if got := addressFile(params{}); got != "" {
		t.Errorf("no LOG: %q", got)
	}
}

func TestPrepareWebSessions(t *testing.T) {
	state := filepath.Join(t.TempDir(), "state")
	cfg := &config.Config{StateDir: state}
	cfg.Web.Enable = true
	id := privdrop.Identity{Name: "me", UID: os.Geteuid(), GID: os.Getegid()}
	if err := prepareWebSessions(cfg, id); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(state); err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
		t.Fatalf("state directory %v %v", fi, err)
	}
	session := filepath.Join(state, webui.SessionFileName)
	if err := os.WriteFile(session, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := prepareWebSessions(cfg, id); err != nil {
		t.Errorf("an existing session file: %v", err)
	}
	// A session file linked elsewhere, or with a second name, is refused.
	if err := os.Remove(session); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, session); err != nil {
		t.Fatal(err)
	}
	if err := prepareWebSessions(cfg, id); err == nil {
		t.Error("a linked session file was accepted")
	}
	if err := os.Remove(session); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(target, session); err != nil {
		t.Skipf("no hard link across temporary directories: %v", err)
	}
	if err := prepareWebSessions(cfg, id); err == nil {
		t.Error("a session file with two links was accepted")
	}
}
