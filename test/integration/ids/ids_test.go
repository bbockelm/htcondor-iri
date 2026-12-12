//go:build linux || darwin

// Package ids_test changes the facility's short name and renames the
// compute resource of a running deployment, each across a restart, with
// a job and an incident naming the resource.
package ids_test

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bbockelm/htcondor-iri/internal/condortest"
	"github.com/bbockelm/htcondor-iri/internal/config"
)

func TestMain(m *testing.M) {
	os.Exit(condortest.Run(m, condortest.Options{}))
}

func TestRenameAcrossRestarts(t *testing.T) {
	env := condortest.Get(t)
	ck := condortest.NewChecks(t)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	alice := env.Client("alice")
	public := env.Client("")
	poolID := env.ComputeID

	// The first start saved the ids derived from the short name: the ones
	// the deployment published before ids.json existed.
	stored := readIDs(t, env)
	ck.Check("seeded", poolID == config.ResourceID("demo", config.KindCompute, "pool") && stored["compute/pool"] == poolID &&
		stored["filesystem/home"] == env.Filesystems["home"] && stored[config.KeyFacility] == config.FacilityID("demo"),
		"compute/pool %s (published %s), ids.json %v", stored["compute/pool"], poolID, stored)

	// A job and an incident that name the compute resource.
	dir := filepath.Join(env.Home("alice"), "iri-ids")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	r, err := alice.Do(ctx, http.MethodPost, "/compute/job/"+poolID, map[string]any{
		"name": "ids", "executable": "/bin/sh", "arguments": []string{"-c", "echo ok"}, "directory": dir,
		"stdout_path": "ids.out", "stderr_path": "ids.err",
		"resources":  map[string]any{"node_count": 1, "process_count": 1, "memory": 64 << 20},
		"attributes": map[string]any{"duration": 600},
	}, nil)
	if err != nil || r.Status != http.StatusOK {
		t.Fatalf("submit: %v %+v", err, r)
	}
	jobID := condortest.Str(r.JSON(), "id")
	j, err := alice.WaitJob(ctx, poolID, jobID, 4*time.Minute)
	ck.Check("job", err == nil && condortest.Str(j, "status", "state") == "completed", "%s %v", condortest.Str(j, "status", "state"), err)
	out, errs, err := env.IRI(ctx, "incident", "open", "-name", "Renamed resource", "-resource", "pool")
	incident := strings.TrimSpace(out)
	ck.Check("incident", err == nil && incident != "", "%q %v %s", out, err, errs)

	// The short name changes: every id stays.
	if err := env.AppendConfig("IRI_FACILITY_SHORT_NAME = renamed"); err != nil {
		t.Fatal(err)
	}
	if err := env.RestartServer(ctx); err != nil {
		t.Fatal(err)
	}
	r, err = public.Do(ctx, http.MethodGet, "/facility", nil, nil)
	ck.Check("short-name", err == nil && condortest.Str(r.JSON(), "short_name") == "renamed" && condortest.Str(r.JSON(), "id") == config.FacilityID("demo"),
		"%v %s", err, body(r))
	ck.Check("short-name-compute", computeResource(ctx, t, alice) == "pool "+poolID, "%s", computeResource(ctx, t, alice))
	ck.Check("short-name-job", jobState(ctx, alice, poolID, jobID) == "completed", "%s", jobState(ctx, alice, poolID, jobID))

	// The compute resource is renamed in the configuration: config check
	// finds the incident and the job naming pool's id and prints the
	// command that gives it to cluster.
	if err := env.AppendConfig("IRI_COMPUTE_RESOURCES = cluster\nIRI_COMPUTE_cluster_QUEUE = default debug"); err != nil {
		t.Fatal(err)
	}
	_, errs, err = env.IRI(ctx, "config", "check")
	const fix = "htcondor-iri resource rename compute/pool compute/cluster"
	ck.Check("guard", err == nil && strings.Contains(errs, "resource id "+poolID+" is named by 1 incident, 1 event, 1 job") &&
		strings.Contains(errs, "fix: "+fix), "%v\n%s", err, errs)
	out, errs, err = env.IRI(ctx, strings.Fields(fix)[1:]...)
	ck.Check("rename", err == nil && strings.Contains(out, "compute/cluster: "+poolID), "%v %s %s", err, out, errs)
	if err := env.RestartServer(ctx); err != nil {
		t.Fatal(err)
	}
	ck.Check("renamed-compute", computeResource(ctx, t, alice) == "cluster "+poolID, "%s", computeResource(ctx, t, alice))
	ck.Check("renamed-job", jobState(ctx, alice, poolID, jobID) == "completed", "%s", jobState(ctx, alice, poolID, jobID))
	r, err = public.Do(ctx, http.MethodGet, "/status/incidents/"+incident, nil, nil)
	ck.Check("renamed-incident", err == nil && r.Status == http.StatusOK && strings.Contains(string(r.Body), poolID), "%v %s", err, body(r))
	r, err = public.Do(ctx, http.MethodGet, "/status/resources/"+poolID, nil, nil)
	ck.Check("renamed-status", err == nil && r.Status == http.StatusOK && condortest.Str(r.JSON(), "name") == "cluster", "%v %s", err, body(r))
	out, errs, err = env.IRI(ctx, "incident", "list")
	ck.Check("incident-list", err == nil && strings.Contains(out, incident) && strings.Contains(out, "cluster"), "%v %s %s", err, out, errs)
	_, errs, err = env.IRI(ctx, "config", "check")
	ck.Check("guard-clean", err == nil && !strings.Contains(errs, "no configured resource") && !strings.Contains(errs, "not checked"), "%v %s", err, errs)
	stored = readIDs(t, env)
	_, kept := stored["compute/pool"]
	ck.Check("ids-file", stored["compute/cluster"] == poolID && !kept, "%v", stored)
	ck.Done(15)
}

func readIDs(t *testing.T, env *condortest.Env) map[string]string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(env.Dir, "state", config.IDsFileName))
	if err != nil {
		t.Fatal(err)
	}
	var d struct {
		IDs map[string]string `json:"ids"`
	}
	if err := json.Unmarshal(b, &d); err != nil {
		t.Fatal(err)
	}
	return d.IDs
}

// computeResource is "<name> <id>" of the one compute resource.
func computeResource(ctx context.Context, t *testing.T, c *condortest.Client) string {
	t.Helper()
	r, err := c.Do(ctx, http.MethodGet, "/compute/resources", nil, nil)
	if err != nil {
		return err.Error()
	}
	var list []map[string]any
	if err := r.Decode(&list); err != nil || len(list) != 1 {
		return body(r)
	}
	return condortest.Str(list[0], "name") + " " + condortest.Str(list[0], "id")
}

func jobState(ctx context.Context, c *condortest.Client, resource, id string) string {
	r, err := c.Do(ctx, http.MethodGet, "/compute/status/"+resource+"/"+id+"?historical=true", nil, nil)
	if err != nil {
		return err.Error()
	}
	if r.Status != http.StatusOK {
		return body(r)
	}
	return condortest.Str(r.JSON(), "status", "state")
}

func body(r *condortest.Response) string {
	if r == nil {
		return "<no response>"
	}
	return string(r.Body)
}
