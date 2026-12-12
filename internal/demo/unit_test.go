//go:build linux || darwin

package demo

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bbockelm/htcondor-iri/internal/config"
)

func TestSettle(t *testing.T) {
	st, err := settle(Options{}, nil)
	if err != nil || st.Port != DefaultPort || !slices.Equal(st.Users, DefaultUsers) || st.Admin != "alice" ||
		st.URL != "http://localhost:8743" || st.Issuer != "http://localhost:8743/idp" {
		t.Fatalf("defaults: %+v %v", st, err)
	}
	prev := &State{Port: 9000, Users: []string{"carol", "dave"}, Admin: "dave"}
	if st, err := settle(Options{}, prev); err != nil || st.Port != 9000 || !slices.Equal(st.Users, prev.Users) || st.Admin != "dave" {
		t.Fatalf("from the last run: %+v %v", st, err)
	}
	if st, err := settle(Options{Port: 9100, Users: []string{"erin"}}, prev); err != nil || st.Port != 9100 || st.Admin != "erin" {
		t.Fatalf("flags over the last run: %+v %v", st, err)
	}
	bad := []Options{
		{Users: []string{"Alice"}},
		{Users: []string{"root"}},
		{Users: []string{"a", "a"}},
		{Users: []string{"a/b"}},
		{Admin: "mallory"},
		{Port: 70000},
	}
	for _, o := range bad {
		if _, err := settle(o, nil); err == nil {
			t.Errorf("settle(%+v) accepted", o)
		}
	}
}

func TestConditionEnv(t *testing.T) {
	env, dropped := conditionEnv([]string{"PATH=/bin", "CONDOR_CONFIG=/etc/condor/condor_config", "_CONDOR_SCHEDD_NAME=x", "_condor_LOG=/tmp", "HOME=/h"}, "/d/condor_config")
	want := []string{"PATH=/bin", "HOME=/h", "CONDOR_CONFIG=/d/condor_config"}
	if !slices.Equal(env, want) || len(dropped) != 3 {
		t.Fatalf("env %v dropped %v", env, dropped)
	}
}

func TestStartedPids(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "log"), 0o755); err != nil {
		t.Fatal(err)
	}
	log := `12/12/26 08:00:00 ** condor_master (CONDOR_MASTER) STARTING UP
12/12/26 08:00:01 Started DaemonCore process "/sbin/condor_collector", pid and pgroup = 100
12/12/26 09:00:00 ** condor_master (CONDOR_MASTER) STARTING UP
12/12/26 09:00:01 Started DaemonCore process "/sbin/condor_collector", pid and pgroup = 200
12/12/26 09:00:01 Started process "/bin/htcondor-iri", pid and pgroup = 201
`
	if err := os.WriteFile(filepath.Join(dir, "log", "MasterLog"), []byte(log), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := startedPids(dir); !slices.Equal(got, []int{200, 201}) {
		t.Fatalf("startedPids = %v, want the last start's [200 201]", got)
	}
}

// The configuration the demo writes is one the server accepts, with the
// demo's provider, the web interface and both filesystems.
func TestConfigAccepted(t *testing.T) {
	dir := t.TempDir()
	if err := makeLayout(dir); err != nil {
		t.Fatal(err)
	}
	st, err := settle(Options{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeUserFiles(dir, st); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "condor_config")
	bins := binaries{Master: "/x/sbin/condor_master", SBin: "/x/sbin", Bin: "/x/bin", HTCondorDB: "/x/htcondordb", Self: "/x/htcondor-iri"}
	if err := writeConfig(file, configParams{Dir: dir, Bin: bins, OSUser: "someone", CollectorPort: 1, IRIPort: 2,
		PublicURL: st.URL, Issuer: st.Issuer, Users: st.Users, Admin: st.Admin, WebClientID: WebClientID}); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Web.Enable || cfg.Web.ClientID != WebClientID || cfg.PublicURL != st.URL || len(cfg.Filesystems) != 2 ||
		len(cfg.AuthProviders) != 1 || cfg.AuthProviders[0].Name != "demo" || cfg.StateDir != filepath.Join(dir, "state") {
		t.Fatalf("config: web %+v public %q filesystems %d providers %+v state %q", cfg.Web, cfg.PublicURL, len(cfg.Filesystems), cfg.AuthProviders, cfg.StateDir)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "idp", "users.map"))
	if strings.Count(string(b), "SCITOKENS") != 2 || !strings.Contains(string(b), `"http://localhost:8743/idp,demo-user-bob" bob`) {
		t.Fatalf("users.map:\n%s", b)
	}
}
