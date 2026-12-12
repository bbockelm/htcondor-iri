package main

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bbockelm/htcondor-iri/backend/apcompute"
	"github.com/bbockelm/htcondor-iri/internal/config"
)

func TestBuildComputeNone(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg, err := config.FromParams(params{"IRI_FACILITY_NAME": "Test", "IRI_FACILITY_SHORT_NAME": "test"})
	if err != nil {
		t.Fatal(err)
	}
	c, err := buildCompute(cfg, nil, log)
	if c != nil || err != nil {
		t.Errorf("no compute resource: %v %v", c, err)
	}
}

// writeConfig writes an HTCondor configuration file holding lines.
func writeConfig(t *testing.T, lines ...string) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "condor_config")
	body := "LOCAL_CONFIG_FILE =\nLOCAL_CONFIG_DIR =\nIRI_FACILITY_NAME = Test\nIRI_FACILITY_SHORT_NAME = test\n" +
		"IRI_COMPUTE_RESOURCES = pool\nIRI_FILESYSTEMS = home\nIRI_FILESYSTEM_home_ROOT = " + dir + "\n" +
		strings.Join(lines, "\n") + "\n"
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestBuildComputeAP(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	// Co-located without a signing key: refused at startup.
	cfg, err := loadConfig(writeConfig(t, "SEC_PASSWORD_DIRECTORY =", "COLLECTOR_HOST = localhost:9618"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := buildCompute(cfg, nil, log); err == nil || !strings.Contains(err.Error(), "SEC_PASSWORD_DIRECTORY") {
		t.Errorf("no signing key: %v", err)
	}

	// REMOTE needs the issuer's credentials.
	cfg, err = loadConfig(writeConfig(t, "IRI_TOPOLOGY = REMOTE", "IRI_SCHEDD_ADDRESS = <127.0.0.1:9618>",
		"IRI_ISSUER_URL = https://iri.example.org/issuer", "IRI_ISSUER_AUDIENCE = ANY"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := buildCompute(cfg, nil, log); err == nil || !strings.Contains(err.Error(), "REMOTE") {
		t.Errorf("remote: %v", err)
	}

	// Co-located with everything: an AP backend, built without contacting
	// anything.
	cfg, err = loadConfig(writeConfig(t,
		"SEC_PASSWORD_DIRECTORY = "+t.TempDir(), "TRUST_DOMAIN = test.example", "UID_DOMAIN = test.example",
		"COLLECTOR_HOST = localhost:9618", "IRI_SERVICE_USER = condor"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ServiceUser != "condor" {
		t.Errorf("service user %q", cfg.ServiceUser)
	}
	c, err := buildCompute(cfg, nil, log)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := c.(*apcompute.Backend); !ok {
		t.Errorf("compute is %T", c)
	}
}
