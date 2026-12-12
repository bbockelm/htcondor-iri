package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/internal/idguard"
	"github.com/bbockelm/htcondor-iri/internal/iriaudit"
	"github.com/bbockelm/htcondor-iri/store"
)

// jobCounts is the mirror's jobs for the guard: one job on each id.
type jobCounts []string

func (j jobCounts) CountBy(_ context.Context, table, constraint, _ string) (map[string]int, error) {
	out := map[string]int{}
	if table == "jobs" && strings.HasPrefix(constraint, "IriJob") {
		for _, id := range j {
			out[id]++
		}
	}
	return out, nil
}

// TestResourceRename walks an operator through renaming the compute
// resource pool to cluster and the facility's short name: config check
// finds the incident and the job that name pool's id and prints the
// command that restores it; after it, both name the configured resource
// again.
func TestResourceRename(t *testing.T) {
	t.Setenv("CONDOR_CONFIG", "ONLY_ENV")
	state := t.TempDir()
	t.Setenv("_CONDOR_IRI_STATE_DIR", state)
	db := store.NewMemory()
	st := store.New(db)
	oldOpen := openStore
	openStore = func(*config.Config) (*store.Store, error) { return st, nil }
	t.Cleanup(func() { openStore = oldOpen })
	reported := reports(t)
	var jobs jobCounts
	oldGuard := guardSources
	guardSources = func(context.Context, *config.Config) (idguard.Sources, error) {
		return idguard.Sources{DB: db, Jobs: &jobs}, nil
	}
	t.Cleanup(func() { guardSources = oldGuard })

	dir := t.TempDir()
	conf := func(name, short, compute string) string {
		path := filepath.Join(dir, name)
		if err := writeFile(path, "IRI_FACILITY_NAME = Test\nIRI_FACILITY_SHORT_NAME = "+short+"\n"+
			"IRI_TLS_CERTIFICATE_FILE =\nIRI_TLS_KEY_FILE =\n"+
			"IRI_COMPUTE_RESOURCES = "+compute+"\nIRI_FILESYSTEMS = home\nIRI_FILESYSTEM_home_ROOT = /home\n"); err != nil {
			t.Fatal(err)
		}
		return path
	}
	before := conf("before.conf", "test", "pool")
	after := conf("after.conf", "renamed", "cluster")
	steps := 0
	ok := func(args ...string) (string, string) {
		t.Helper()
		steps++
		code, out, errs := runCmd(args...)
		if code != 0 {
			t.Fatalf("%v: %d %s", args, code, errs)
		}
		return out, errs
	}

	// Before: an incident on pool (which saves ids.json) and a job.
	opened, _ := ok("incident", "open", "-config", before, "-name", "Down", "-resource", "pool")
	incident := strings.TrimSpace(opened)
	poolID := config.ResourceID("test", config.KindCompute, "pool")
	jobs = jobCounts{poolID}
	if _, errs := ok("config", "check", "-config", before); strings.Contains(errs, "no configured resource") {
		t.Fatalf("orphan before the rename: %s", errs)
	}

	// The configuration renames both: config check reports the orphan
	// and the command that restores it.
	out, errs := ok("config", "check", "-config", after)
	const fix = "htcondor-iri resource rename compute/pool compute/cluster"
	if !strings.Contains(errs, poolID+" is named by 1 incident, 1 event, 1 job") || !strings.Contains(errs, "fix: "+fix) {
		t.Fatalf("config check does not report the orphan:\n%s", errs)
	}
	if !strings.Contains(out, "(renamed) "+config.FacilityID("test")+" (from ids.json)") {
		t.Errorf("the facility id changed with the short name:\n%s", out)
	}

	// Refusals: the old name still configured, the new one not.
	for _, c := range []struct{ conf, want string }{
		{before, "compute/pool is still in IRI_COMPUTE_RESOURCES"},
		{conf("other.conf", "renamed", "other"), "compute/cluster is not in IRI_COMPUTE_RESOURCES"},
	} {
		steps++
		if code, _, errs := runCmd("resource", "rename", "-config", c.conf, "compute/pool", "compute/cluster"); code != 1 || !strings.Contains(errs, c.want) {
			t.Errorf("rename with %s: %d %s", c.conf, code, errs)
		}
	}

	out, _ = ok(append(strings.Fields(fix)[1:], "-config", after)...)
	if !strings.Contains(out, "compute/cluster: "+poolID+" (was compute/pool's)") {
		t.Errorf("rename output: %s", out)
	}
	last := (*reported)[len(*reported)-1]
	if last.Type != iriaudit.ResourceRename || last.Subject != poolID || last.Details["From"] != "compute/pool" || last.Details["To"] != "compute/cluster" {
		t.Errorf("reported %+v", last)
	}

	// After: no orphan, cluster has pool's id, and the incident names it.
	out, errs = ok("config", "check", "-config", after)
	if strings.Contains(errs, "no configured resource") || !strings.Contains(out, "cluster  "+poolID) {
		t.Errorf("after the rename:\n%s\n%s", out, errs)
	}
	out, _ = ok("incident", "list", "-config", after)
	if !strings.Contains(out, incident) || !strings.Contains(out, "cluster") {
		t.Errorf("incident list: %s", out)
	}

	// Renaming back onto a key that has an id: refused without -replace.
	// The server would have seeded pool if the configuration named it.
	if _, _, err := (config.IDStore{Path: filepath.Join(state, config.IDsFileName)}).Ensure(map[string]string{"compute/pool": "11111111-2222-4333-8444-555555555555"}); err != nil {
		t.Fatal(err)
	}
	steps++
	if code, _, errs := runCmd("resource", "rename", "-config", before, "compute/cluster", "compute/pool"); code != 1 || !strings.Contains(errs, "has an id already") || !strings.Contains(errs, "-replace") {
		t.Errorf("rename onto a taken key: %d %s", code, errs)
	}
	out, _ = ok("resource", "rename", "-replace", "-config", before, "compute/cluster", "compute/pool")
	if !strings.Contains(out, "discarded compute/pool's previous id 11111111-2222-4333-8444-555555555555") {
		t.Errorf("replace: %s", out)
	}
	if steps != 10 {
		t.Fatalf("%d steps", steps)
	}
}
