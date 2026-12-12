package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// idParams is a configuration with every kind of id: the facility, the
// site, a compute resource, two filesystems and the Pelican resource.
func idParams(stateDir string, kv ...string) params {
	// CE mode, which may advertise several compute resources.
	p := with(minimal(),
		"IRI_BACKEND", "CE",
		"IRI_COMPUTE_pool_QUEUE", "q", "IRI_COMPUTE_gpu_QUEUE", "q", "IRI_COMPUTE_cluster_QUEUE", "q",
		"IRI_STATE_DIR", stateDir,
		"IRI_SITE_NAME", "Main Site",
		"IRI_COMPUTE_RESOURCES", "pool",
		"IRI_FILESYSTEMS", "home scratch",
		"IRI_FILESYSTEM_home_ROOT", "/home",
		"IRI_FILESYSTEM_scratch_ROOT", "/scratch",
		"IRI_PELICAN_FEDERATION_URL", "osdf://osg-htc.org")
	return with(p, kv...)
}

func resolved(t *testing.T, p params, save bool) *Config {
	t.Helper()
	c, err := FromParams(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.ResolveIDs(save); err != nil {
		t.Fatal(err)
	}
	return c
}

// published are the ids a configuration publishes, by key, read from the
// fields every reader uses.
func published(c *Config) map[string]string {
	out := map[string]string{KeyFacility: c.Facility.ID, KeySite: c.Site.ID}
	for _, r := range c.Resources() {
		out[IDKey(r.Kind, r.Name)] = r.ID
	}
	return out
}

func readFile(t *testing.T, dir string) map[string]string {
	t.Helper()
	ids, err := IDStore{Path: filepath.Join(dir, IDsFileName)}.Read()
	if err != nil {
		t.Fatal(err)
	}
	return ids
}

// TestSeedingKeepsDerivedIDs: the first resolution saves exactly the ids
// derived from the short name, so a deployment keeps the ids it
// published before ids.json existed.
func TestSeedingKeepsDerivedIDs(t *testing.T) {
	dir := t.TempDir()
	c := resolved(t, idParams(dir), true)
	want := map[string]string{
		KeyFacility:          FacilityID("test"),
		KeySite:              SiteID("test", "Main Site"),
		"compute/pool":       ResourceID("test", KindCompute, "pool"),
		"filesystem/home":    ResourceID("test", KindFilesystem, "home"),
		"filesystem/scratch": ResourceID("test", KindFilesystem, "scratch"),
		"service/pelican":    ResourceID("test", KindService, PelicanResourceName),
	}
	got := published(c)
	file := readFile(t, dir)
	checks := 0
	for k, id := range want {
		if got[k] != id || file[k] != id {
			t.Errorf("%s: published %s, saved %s, want %s", k, got[k], file[k], id)
		}
		checks++
	}
	if len(file) != len(want) || len(got) != len(want) {
		t.Errorf("file %v, published %v", file, got)
	}
	for _, e := range c.IDs {
		if e.Source != IDSeeded {
			t.Errorf("%s: source %s, want %s", e.Key, e.Source, IDSeeded)
		}
	}
	// The second resolution reads them.
	for _, e := range resolved(t, idParams(dir), true).IDs {
		if e.Source != IDFile {
			t.Errorf("%s: source %s on the second resolution", e.Key, e.Source)
		}
	}
	// The example configuration's golden ids are what its first start
	// saves.
	ex := filepath.Join("..", "..", "examples", "ap-colocated.conf")
	t.Setenv("CONDOR_CONFIG", "ONLY_ENV")
	t.Setenv("_CONDOR_IRI_STATE_DIR", t.TempDir())
	ec, err := LoadFile(ex)
	if err != nil {
		t.Fatal(err)
	}
	if err := ec.ResolveIDs(true); err != nil {
		t.Fatal(err)
	}
	for name, id := range map[string]string{"pool": "376d8b97-be9d-50d5-af5b-66b1946b4f3e", "home": "b81a5901-cbb3-5e74-8e5a-8d262e604c45", "staging": "992240f4-9953-50f9-a967-914dda8da43d"} {
		found := false
		for _, r := range ec.Resources() {
			if r.Name == name {
				found = r.ID == id
			}
		}
		if !found {
			t.Errorf("example %s: id is not %s", name, id)
		}
		checks++
	}
	if checks != 9 {
		t.Fatalf("%d checks", checks)
	}
}

// TestShortNameChangeKeepsIDs: once saved, the ids no longer depend on
// IRI_FACILITY_SHORT_NAME (or the site's name).
func TestShortNameChangeKeepsIDs(t *testing.T) {
	dir := t.TempDir()
	before := published(resolved(t, idParams(dir), true))
	after := resolved(t, idParams(dir, "IRI_FACILITY_SHORT_NAME", "renamed", "IRI_SITE_NAME", "Other Site"), true)
	if after.Facility.ShortName != "renamed" {
		t.Fatal("short name not changed")
	}
	got := published(after)
	for k, id := range before {
		if got[k] != id {
			t.Errorf("%s: %s after the rename, was %s", k, got[k], id)
		}
	}
	if len(before) != 6 {
		t.Fatalf("%d ids", len(before))
	}
	// A resource added afterwards is seeded from the new short name.
	added := resolved(t, idParams(dir, "IRI_FACILITY_SHORT_NAME", "renamed", "IRI_COMPUTE_RESOURCES", "pool gpu"), true)
	if e, _ := added.ID("compute/gpu"); e.ID != ResourceID("renamed", KindCompute, "gpu") || e.Source != IDSeeded {
		t.Errorf("new resource: %+v", e)
	}
	// Read-only, nothing is written: a configuration that adds a resource
	// shows its derived id, unsaved.
	ro := resolved(t, idParams(dir, "IRI_FILESYSTEMS", "home scratch data", "IRI_FILESYSTEM_data_ROOT", "/data", "IRI_FILESYSTEM_data_LOGICAL_NAME", "project"), false)
	if e, _ := ro.ID("filesystem/data"); e.Source != IDUnsaved || e.ID != ResourceID("test", KindFilesystem, "data") {
		t.Errorf("read-only: %+v", e)
	}
	if _, ok := readFile(t, dir)["filesystem/data"]; ok {
		t.Error("a read-only resolution wrote ids.json")
	}
}

// TestRename: the id moves to the new key, and the configuration naming
// the new key publishes it.
func TestRename(t *testing.T) {
	dir := t.TempDir()
	old := resolved(t, idParams(dir), true)
	poolID := old.Compute[0].ID
	s := IDStore{Path: old.IDsPath()}

	id, replaced, err := s.Rename("compute/pool", "compute/cluster", "", false)
	if err != nil || id != poolID || replaced != "" {
		t.Fatalf("rename: %s %q %v", id, replaced, err)
	}
	c := resolved(t, idParams(dir, "IRI_COMPUTE_RESOURCES", "cluster"), true)
	if c.Compute[0].Name != "cluster" || c.Compute[0].ID != poolID {
		t.Errorf("cluster: %+v, want id %s", c.Compute[0], poolID)
	}
	if _, ok := readFile(t, dir)["compute/pool"]; ok {
		t.Error("compute/pool kept its entry")
	}

	// Onto a key with an id: refused, unless replace.
	if _, _, err := s.Rename("filesystem/home", "filesystem/scratch", "", false); !errors.Is(err, ErrIDTaken) {
		t.Errorf("rename onto a taken key: %v", err)
	}
	homeID, scratchID := old.Filesystems[0].ID, old.Filesystems[1].ID
	id, replaced, err = s.Rename("filesystem/home", "filesystem/scratch", "", true)
	if err != nil || id != homeID || replaced != scratchID {
		t.Errorf("replace: %s %s %v", id, replaced, err)
	}
	// A key the file does not hold moves the id given for it (its
	// derived one), unless another key has that id.
	if _, _, err := s.Rename("compute/gone", "compute/new", "", false); err == nil {
		t.Error("renamed a key with no id")
	}
	derived := ResourceID("test", KindCompute, "legacy")
	if id, _, err := s.Rename("compute/legacy", "compute/modern", derived, false); err != nil || id != derived {
		t.Errorf("rename from a derived id: %s %v", id, err)
	}
	if _, _, err := s.Rename("compute/other", "compute/third", poolID, false); err == nil {
		t.Error("moved an id another key holds")
	}
	// A seed another key holds gets a random id instead.
	c = resolved(t, idParams(dir, "IRI_COMPUTE_RESOURCES", "cluster pool"), true)
	if e, _ := c.ID("compute/pool"); e.ID == poolID || e.ID == "" || e.Source != IDSeeded {
		t.Errorf("re-added pool: %+v (cluster has %s)", e, poolID)
	}
}

// TestOverrides: an IRI_*_ID knob wins over ids.json; one that is not a
// UUID, or that repeats another id, is refused.
func TestOverrides(t *testing.T) {
	dir := t.TempDir()
	resolved(t, idParams(dir), true)
	const (
		fac  = "11111111-2222-4333-8444-555555555555"
		pool = "AAAAAAAA-BBBB-4CCC-8DDD-EEEEEEEEEEEE"
		pel  = "99999999-8888-4777-8666-555555555555"
	)
	c := resolved(t, idParams(dir, "IRI_FACILITY_ID", fac, "IRI_COMPUTE_POOL_ID", pool, "IRI_SERVICE_PELICAN_ID", pel), true)
	if c.Facility.ID != fac || c.Compute[0].ID != strings.ToLower(pool) || c.PelicanResourceID() != pel {
		t.Errorf("overrides not applied: %s %s %s", c.Facility.ID, c.Compute[0].ID, c.PelicanResourceID())
	}
	if e, _ := c.ID("compute/pool"); e.Source != IDOverride || e.Knob() != "IRI_COMPUTE_pool_ID" {
		t.Errorf("entry %+v knob %s", e, e.Knob())
	}
	if file := readFile(t, dir); file["compute/pool"] != ResourceID("test", KindCompute, "pool") {
		t.Errorf("an override changed ids.json: %v", file)
	}
	refused := 0
	for _, bad := range []params{
		idParams(dir, "IRI_SITE_ID", "not-a-uuid"),
		idParams(dir, "IRI_SITE_ID", "{"+fac+"}"),
		idParams(dir, "IRI_SITE_ID", "00000000-0000-0000-0000-000000000000"),
		idParams(dir, "IRI_FACILITY_ID", fac, "IRI_FILESYSTEM_home_ID", strings.ToUpper(fac)),
	} {
		if _, err := FromParams(bad); err == nil {
			t.Errorf("accepted %v", bad)
		} else {
			refused++
		}
	}
	// An override that is another configured resource's id in ids.json.
	c, err := FromParams(idParams(dir, "IRI_FILESYSTEM_scratch_ID", ResourceID("test", KindFilesystem, "home")))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.ResolveIDs(true); err == nil || !strings.Contains(err.Error(), "same id") {
		t.Errorf("duplicate with the file: %v", err)
	} else {
		refused++
	}
	if refused != 5 {
		t.Fatalf("%d refused", refused)
	}
	if c, _ := FromParams(with(minimal(), "IRI_SERVICE_PELICAN_ID", pel)); c == nil || !strings.Contains(strings.Join(c.Warnings, "\n"), "IRI_SERVICE_PELICAN_ID") {
		t.Error("no warning for a Pelican override without a federation")
	}
}

func TestIDFileRefused(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, IDsFileName)
	n := 0
	for body, want := range map[string]string{
		`{"version": 2, "ids": {}}`: "format version 2",
		`{"version": 1, "ids": {"compute/a": "11111111-2222-4333-8444-555555555555", "compute/b": "11111111-2222-4333-8444-555555555555"}}`: "to both",
		`{"version": 1, "ids": {"compute/a": "x"}}`:                                    "not a UUID",
		`{"version": 1, "ids": {"compute/A": "11111111-2222-4333-8444-555555555555"}}`: "not lower case",
		`not json`: "invalid character",
	} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := IDStore{Path: path}.Read()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", body, err, want)
		}
		n++
	}
	if n != 5 {
		t.Fatal(n)
	}
}

func TestIDKeys(t *testing.T) {
	for key, knob := range map[string]string{
		KeyFacility: "IRI_FACILITY_ID", KeySite: "IRI_SITE_ID", "compute/pool": "IRI_COMPUTE_pool_ID",
		"filesystem/home": "IRI_FILESYSTEM_home_ID", "service/pelican": "IRI_SERVICE_PELICAN_ID",
	} {
		if got := OverrideKnob(key); got != knob {
			t.Errorf("OverrideKnob(%s) = %s", key, got)
		}
	}
	if k, n, err := ParseIDKey("Compute/GPU_1"); err != nil || IDKey(k, n) != "compute/gpu_1" {
		t.Errorf("ParseIDKey: %s %s %v", k, n, err)
	}
	for _, bad := range []string{"pool", "service/pelican", "site/x", "compute/a b", "compute/"} {
		if _, _, err := ParseIDKey(bad); err == nil {
			t.Errorf("ParseIDKey(%q) accepted", bad)
		}
	}
}

// envEnsure makes the test binary a process that seeds ids.json once:
// the concurrent-writers test starts several.
const envEnsure = "IRI_TEST_ENSURE_IDS"

func TestMain(m *testing.M) {
	if path := os.Getenv(envEnsure); path != "" {
		ids, _, err := IDStore{Path: path}.Ensure(contendedSeeds())
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		_ = json.NewEncoder(os.Stdout).Encode(ids)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// contendedSeeds include one whose seed another key holds already, so
// each writer that adds it would pick its own random id.
func contendedSeeds() map[string]string {
	s := map[string]string{"facility": FacilityID("x")}
	for i := range 8 {
		s[fmt.Sprintf("compute/r%d", i)] = ResourceID("x", KindCompute, fmt.Sprint(i))
	}
	s["compute/again"] = ResourceID("x", KindCompute, "0")
	return s
}

// TestConcurrentFirstNeed: writers that create ids.json at once, threads
// of one process and separate processes, all end with the same ids, even
// for a key each would have given a random id.
func TestConcurrentFirstNeed(t *testing.T) {
	for _, mode := range []string{"goroutines", "processes"} {
		t.Run(mode, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "state", IDsFileName)
			const n = 6
			results := make([]map[string]string, n)
			errs := make([]error, n)
			var wg sync.WaitGroup
			for i := range n {
				wg.Go(func() {
					if mode == "goroutines" {
						results[i], _, errs[i] = IDStore{Path: path}.Ensure(contendedSeeds())
						return
					}
					cmd := exec.Command(os.Args[0], "-test.run=^$")
					cmd.Env = append(os.Environ(), envEnsure+"="+path)
					out, err := cmd.Output()
					if err != nil {
						errs[i] = fmt.Errorf("%w: %s", err, out)
						return
					}
					errs[i] = json.Unmarshal(out, &results[i])
				})
			}
			wg.Wait()
			final, err := IDStore{Path: path}.Read()
			if err != nil {
				t.Fatal(err)
			}
			if len(final) != 10 {
				t.Fatalf("%d ids saved: %v", len(final), final)
			}
			for i := range n {
				if errs[i] != nil {
					t.Fatalf("writer %d: %v", i, errs[i])
				}
				for k, id := range final {
					if results[i][k] != id {
						t.Errorf("writer %d: %s = %s, saved %s", i, k, results[i][k], id)
					}
				}
			}
			if final["compute/again"] == final["compute/r0"] {
				t.Error("two keys share an id")
			}
		})
	}
}
