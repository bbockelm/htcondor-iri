package main

import (
	"io"
	"log/slog"
	"os"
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

func TestLogFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "IriLog")
	for i, msg := range []string{"first run", "second run"} {
		f, err := openLogFile(path)
		if err != nil {
			t.Fatal(err)
		}
		newLogger(f, false).Info(msg, "run", i)
		// The libraries' default logger follows, at warnings and above.
		slog.Info("library chatter")
		slog.Warn("library warning")
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	got := string(b)
	if strings.Count(got, "\n") != 4 || !strings.Contains(got, "msg=\"first run\"") ||
		!strings.Contains(got, "msg=\"second run\"") || strings.Count(got, "library warning") != 2 ||
		strings.Contains(got, "library chatter") {
		t.Errorf("log file (appended across two opens, library INFO filtered):\n%s", got)
	}
	if _, err := openLogFile(filepath.Join(t.TempDir(), "missing", "IriLog")); err == nil {
		t.Error("a log file in a missing directory opened")
	}
}
