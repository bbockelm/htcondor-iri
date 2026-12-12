package main

import (
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bbockelm/htcondor-iri/internal/config"
)

type params map[string]string

func (p params) Get(k string) (string, bool) { v, ok := p[k]; return v, ok }

func TestBuildAuthenticators(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	base := params{"IRI_FACILITY_NAME": "Test", "IRI_FACILITY_SHORT_NAME": "test"}
	cfg, err := config.FromParams(base)
	if err != nil {
		t.Fatal(err)
	}
	auths, _, err := buildAuthenticators(cfg, log)
	if err != nil || len(auths) != 0 {
		t.Errorf("no providers: %v %v", auths, err)
	}

	missing := filepath.Join(t.TempDir(), "projects.json")
	withAmsc := params{
		"IRI_AUTH_PROVIDERS":        "amsc",
		"IRI_AUTH_amsc_TYPE":        "amsc_keycard",
		"IRI_AUTH_amsc_ISSUER":      "https://keycard.example.org",
		"IRI_AUTH_amsc_AUDIENCE":    "https://iri.example.org",
		"IRI_AUTH_amsc_PROJECT_MAP": missing,
	}
	for k, v := range base {
		withAmsc[k] = v
	}
	cfg, err = config.FromParams(withAmsc)
	if err != nil {
		t.Fatal(err)
	}
	// The provider is really built: its missing project map refuses startup.
	if _, _, err := buildAuthenticators(cfg, log); err == nil || !strings.Contains(err.Error(), "projects.json") {
		t.Errorf("missing project map: %v", err)
	}
}
