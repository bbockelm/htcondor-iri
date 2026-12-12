package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/bbockelm/htcondor-iri/iri"
)

// params is a Params from a map; keys are matched without case, like
// HTCondor's.
type params map[string]string

func (p params) Get(key string) (string, bool) {
	for k, v := range p {
		if strings.EqualFold(k, key) {
			return v, true
		}
	}
	return "", false
}

func minimal() params {
	return params{
		"IRI_FACILITY_NAME":       "Test Facility",
		"IRI_FACILITY_SHORT_NAME": "test",
	}
}

func with(p params, kv ...string) params {
	out := params{}
	for k, v := range p {
		out[k] = v
	}
	for i := 0; i+1 < len(kv); i += 2 {
		out[kv[i]] = kv[i+1]
	}
	return out
}

func TestExampleConfig(t *testing.T) {
	path, err := filepath.Abs("../../examples/ap-colocated.conf")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONDOR_CONFIG", "ONLY_ENV") // keep the host's configuration out
	c, err := LoadFile(path)
	if err != nil {
		t.Fatalf("LoadFile: %v", err)
	}
	if c.Backend != BackendAP || c.Topology != TopologyColocated || c.Listen != ":443" {
		t.Errorf("backend/topology/listen = %s/%s/%s", c.Backend, c.Topology, c.Listen)
	}
	if c.Facility.Name != "Center for High Throughput Computing" || c.Facility.ShortName != "chtc" || c.Facility.URL != "https://chtc.cs.wisc.edu" {
		t.Errorf("facility = %+v", c.Facility)
	}
	if c.Site.Name != "UW-Madison" || c.Site.Locality != "Madison" || c.Site.StateOrProvince != "WI" || c.Site.Country != "United States" {
		t.Errorf("site = %+v", c.Site)
	}
	if len(c.Compute) != 1 || c.Compute[0].Name != "pool" || c.Compute[0].Description != "CHTC HTC pool" {
		t.Errorf("compute = %+v", c.Compute)
	}
	if len(c.Filesystems) != 2 {
		t.Fatalf("filesystems = %+v", c.Filesystems)
	}
	if fs := c.Filesystems[1]; fs.Name != "staging" || fs.Root != "/staging" || fs.LogicalName != "project" {
		t.Errorf("staging = %+v", fs)
	}
	if len(c.AuthProviders) != 2 || c.AuthProviders[0].Type != AuthAmscKeycard || c.AuthProviders[1].Issuer != "https://cilogon.org" {
		t.Errorf("auth = %+v", c.AuthProviders)
	}
	if c.AccountSource != AccountHTCondor || c.AccountAttribute != "ProjectName" {
		t.Errorf("account = %s %s", c.AccountSource, c.AccountAttribute)
	}
	if c.IdempotencyHistoryWindow != 24*time.Hour {
		t.Errorf("window = %v", c.IdempotencyHistoryWindow)
	}
	// Co-located with SPOOL, the state directory is in it.
	if c.StateDir != "/spool/iri" {
		t.Errorf("state dir = %s", c.StateDir)
	}
	// The ids `config check` prints for the example; they must never change.
	want := map[string]string{
		"pool":    "376d8b97-be9d-50d5-af5b-66b1946b4f3e",
		"home":    "b81a5901-cbb3-5e74-8e5a-8d262e604c45",
		"staging": "992240f4-9953-50f9-a967-914dda8da43d",
	}
	got := map[string]string{}
	for _, r := range c.Resources() {
		got[r.Name] = r.ID
	}
	for name, id := range want {
		if got[name] != id {
			t.Errorf("id of %s = %s, want %s", name, got[name], id)
		}
	}
	if v, ok := c.Param("IRI_AUTH_amsc_AUDIENCE"); !ok || v != "https://iri.chtc.wisc.edu" {
		t.Errorf("Param = %q %v", v, ok)
	}
}

func TestDefaults(t *testing.T) {
	c, err := FromParams(minimal())
	if err != nil {
		t.Fatal(err)
	}
	if c.Backend != BackendAP || c.Topology != TopologyColocated || c.Listen != ":8443" ||
		c.AccountSource != AccountNone || c.AccountAttribute != "ProjectName" ||
		c.IdempotencyHistoryWindow != 86400*time.Second || c.StateDir != "/var/lib/htcondor-iri" {
		t.Errorf("defaults: %+v", c)
	}
	if c.LogFile != "" {
		t.Errorf("log file defaults to standard error, got %q", c.LogFile)
	}
	if c.Site.Name != "Test Facility" {
		t.Errorf("site name defaults to facility name, got %q", c.Site.Name)
	}
	if len(c.Warnings) != 2 {
		t.Errorf("warnings = %q, want the empty compute and auth warnings", c.Warnings)
	}
	if c.ServiceUser != "condor" || c.StatusStore != StatusStoreHTCondorDB || c.AccountCoresPerNode != 0 ||
		c.AccountDefaultAllocation != 0 || c.AccountAllocations != nil || c.AccountHistoryLimit != 100000 || c.PelicanFederation != "" {
		t.Errorf("status/account defaults: %+v", c)
	}
}

func TestLogFile(t *testing.T) {
	c, err := FromParams(with(minimal(), "IRI_LOG", "/var/log/condor/IriLog"))
	if err != nil {
		t.Fatal(err)
	}
	if c.LogFile != "/var/log/condor/IriLog" {
		t.Errorf("log file = %q", c.LogFile)
	}

	// Unset, a co-located server logs beside the other daemons; an
	// off-host one to standard error (the journal); set to nothing, to
	// standard error.
	for _, tc := range []struct {
		name string
		p    params
		want string
	}{
		{"co-located", with(minimal(), "LOG", "/var/log/condor"), "/var/log/condor/IriLog"},
		{"co-located, set to nothing", with(minimal(), "LOG", "/var/log/condor", "IRI_LOG", ""), ""},
		{"off-host", with(minimal(), "LOG", "/var/log/condor", "IRI_TOPOLOGY", "REMOTE", "IRI_SCHEDD_NAME", "ap.example.org",
			"IRI_PUBLIC_URL", "https://iri.example.org"), ""},
	} {
		c, err := FromParams(tc.p)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if c.LogFile != tc.want {
			t.Errorf("%s: log file = %q, want %q", tc.name, c.LogFile, tc.want)
		}
	}
}

func TestAccountAndStorageKnobs(t *testing.T) {
	c, err := FromParams(with(minimal(),
		"IRI_ACCOUNT_SOURCE", "htcondor",
		"IRI_ACCOUNT_ATTRIBUTE", "AcctGroup",
		"IRI_ACCOUNT_CORES_PER_NODE", "64",
		"IRI_ACCOUNT_DEFAULT_ALLOCATION", "1000.5",
		"IRI_ACCOUNT_ALLOCATIONS", "UW-Madison_Physics:5000, proj:2 a:b:7",
		"IRI_ACCOUNT_HISTORY_LIMIT", "5000",
		"IRI_SERVICE_USER", "iri",
		"IRI_STATUS_STORE", "Memory",
		"IRI_PELICAN_FEDERATION_URL", "pelican://osg-htc.org/",
		"IRI_FILESYSTEMS", "home staging scratch",
		"IRI_FILESYSTEM_home_ROOT", "/home",
		"IRI_FILESYSTEM_staging_ROOT", "/staging", "IRI_FILESYSTEM_staging_LOGICAL_NAME", "project",
		"IRI_FILESYSTEM_staging_USER_PATH", "/staging/%u/", "IRI_FILESYSTEM_staging_TYPE", "nfs",
		"IRI_FILESYSTEM_scratch_ROOT", "/scratch", "IRI_FILESYSTEM_scratch_PURGE_DAYS", "30",
	))
	if err != nil {
		t.Fatal(err)
	}
	if c.AccountAttribute != "AcctGroup" || c.AccountCoresPerNode != 64 || c.AccountDefaultAllocation != 1000.5 || c.AccountHistoryLimit != 5000 {
		t.Errorf("account knobs %+v", c)
	}
	want := map[string]float64{"UW-Madison_Physics": 5000, "proj": 2, "a:b": 7}
	if len(c.AccountAllocations) != len(want) {
		t.Errorf("allocations %v", c.AccountAllocations)
	}
	for k, v := range want {
		if c.AccountAllocations[k] != v {
			t.Errorf("allocation %s = %v, want %v", k, c.AccountAllocations[k], v)
		}
	}
	if c.ServiceUser != "iri" || c.StatusStore != StatusStoreMemory || c.PelicanFederation != "pelican://osg-htc.org" {
		t.Errorf("service/status/pelican %q %q %q", c.ServiceUser, c.StatusStore, c.PelicanFederation)
	}
	home, staging, scratch := c.Filesystems[0], c.Filesystems[1], c.Filesystems[2]
	if home.UserPath != "/home/%u" || staging.UserPath != "/staging/%u" || staging.Type != "nfs" || scratch.UserPath != "/scratch" || scratch.PurgeDays != 30 {
		t.Errorf("filesystems %+v", c.Filesystems)
	}
	var kinds []string
	for _, r := range c.Resources() {
		kinds = append(kinds, r.Kind+":"+r.Name)
	}
	if got := strings.Join(kinds, " "); got != "filesystem:home filesystem:staging filesystem:scratch service:pelican" {
		t.Errorf("resources %s", got)
	}
}

func TestValidation(t *testing.T) {
	cases := []struct {
		name string
		p    params
		knob string // must appear in the error
	}{
		{"no facility name", params{"IRI_FACILITY_SHORT_NAME": "x"}, "IRI_FACILITY_NAME"},
		{"no short name", params{"IRI_FACILITY_NAME": "x"}, "IRI_FACILITY_SHORT_NAME"},
		{"bad short name", with(minimal(), "IRI_FACILITY_SHORT_NAME", "a b/c"), "IRI_FACILITY_SHORT_NAME"},
		{"bad backend", with(minimal(), "IRI_BACKEND", "slurm"), "IRI_BACKEND"},
		{"bad topology", with(minimal(), "IRI_TOPOLOGY", "cloud"), "IRI_TOPOLOGY"},
		{"remote without schedd", with(minimal(), "IRI_TOPOLOGY", "REMOTE"), "IRI_SCHEDD_NAME"},
		{"bad public url", with(minimal(), "IRI_PUBLIC_URL", "iri.example.org"), "IRI_PUBLIC_URL"},
		{"tls half", with(minimal(), "IRI_TLS_CERTIFICATE_FILE", "/c"), "IRI_TLS_CERTIFICATE_FILE"},
		{"bad facility url", with(minimal(), "IRI_FACILITY_URL", "ftp://x"), "IRI_FACILITY_URL"},
		{"two AP compute", with(minimal(), "IRI_COMPUTE_RESOURCES", "a b"), "IRI_COMPUTE_RESOURCES"},
		{"duplicate compute", with(minimal(), "IRI_BACKEND", "CE", "IRI_COMPUTE_RESOURCES", "a A", "IRI_COMPUTE_a_QUEUE", "q"), "listed twice"},
		{"CE without queue", with(minimal(), "IRI_BACKEND", "CE", "IRI_COMPUTE_RESOURCES", "cpu"), "IRI_COMPUTE_cpu_QUEUE"},
		{"bad name", with(minimal(), "IRI_FILESYSTEMS", "my-fs"), "IRI_FILESYSTEMS"},
		{"root missing", with(minimal(), "IRI_FILESYSTEMS", "home"), "IRI_FILESYSTEM_home_ROOT"},
		{"root relative", with(minimal(), "IRI_FILESYSTEMS", "home", "IRI_FILESYSTEM_home_ROOT", "home"), "not an absolute path"},
		{"root slash", with(minimal(), "IRI_FILESYSTEMS", "all", "IRI_FILESYSTEM_all_ROOT", "/"), "refused"},
		{"root slash uncleaned", with(minimal(), "IRI_FILESYSTEMS", "all", "IRI_FILESYSTEM_all_ROOT", "/tmp/.."), "refused"},
		{"root twice", with(minimal(), "IRI_FILESYSTEMS", "a b", "IRI_FILESYSTEM_a_ROOT", "/data", "IRI_FILESYSTEM_b_ROOT", "/data/",
			"IRI_FILESYSTEM_a_LOGICAL_NAME", "home", "IRI_FILESYSTEM_b_LOGICAL_NAME", "home"), "already used"},
		{"bad logical name", with(minimal(), "IRI_FILESYSTEMS", "data", "IRI_FILESYSTEM_data_ROOT", "/data"), "IRI_FILESYSTEM_data_LOGICAL_NAME"},
		{"auth no type", with(minimal(), "IRI_AUTH_PROVIDERS", "x"), "IRI_AUTH_x_TYPE"},
		{"auth bad type", with(minimal(), "IRI_AUTH_PROVIDERS", "x", "IRI_AUTH_x_TYPE", "saml"), "IRI_AUTH_x_TYPE"},
		{"amsc no audience", with(minimal(), "IRI_AUTH_PROVIDERS", "x", "IRI_AUTH_x_TYPE", "amsc_keycard", "IRI_AUTH_x_PROJECT_MAP", "/m"), "IRI_AUTH_x_AUDIENCE"},
		{"amsc no map", with(minimal(), "IRI_AUTH_PROVIDERS", "x", "IRI_AUTH_x_TYPE", "amsc_keycard", "IRI_AUTH_x_AUDIENCE", "a"), "IRI_AUTH_x_PROJECT_MAP"},
		{"oidc no issuer", with(minimal(), "IRI_AUTH_PROVIDERS", "x", "IRI_AUTH_x_TYPE", "oidc", "IRI_AUTH_x_MAPFILE", "/m"), "IRI_AUTH_x_ISSUER"},
		{"oidc bad issuer", with(minimal(), "IRI_AUTH_PROVIDERS", "x", "IRI_AUTH_x_TYPE", "oidc", "IRI_AUTH_x_ISSUER", "cilogon", "IRI_AUTH_x_MAPFILE", "/m"), "IRI_AUTH_x_ISSUER"},
		{"amsc no issuer", with(minimal(), "IRI_AUTH_PROVIDERS", "x", "IRI_AUTH_x_TYPE", "amsc_keycard", "IRI_AUTH_x_AUDIENCE", "a", "IRI_AUTH_x_PROJECT_MAP", "/m"), "IRI_AUTH_x_ISSUER"},
		{"oidc no audience", with(minimal(), "IRI_AUTH_PROVIDERS", "x", "IRI_AUTH_x_TYPE", "oidc", "IRI_AUTH_x_ISSUER", "https://i", "IRI_AUTH_x_MAPFILE", "/m"), "IRI_AUTH_x_AUDIENCE"},
		{"oidc no mapfile", with(minimal(), "IRI_AUTH_PROVIDERS", "x", "IRI_AUTH_x_TYPE", "oidc", "IRI_AUTH_x_ISSUER", "https://i"), "IRI_AUTH_x_MAPFILE"},
		{"bad account", with(minimal(), "IRI_ACCOUNT_SOURCE", "ldap"), "IRI_ACCOUNT_SOURCE"},
		{"bad window", with(minimal(), "IRI_IDEMPOTENCY_HISTORY_WINDOW", "1d"), "IRI_IDEMPOTENCY_HISTORY_WINDOW"},
		{"zero window", with(minimal(), "IRI_IDEMPOTENCY_HISTORY_WINDOW", "0"), "IRI_IDEMPOTENCY_HISTORY_WINDOW"},
		{"relative state dir", with(minimal(), "IRI_STATE_DIR", "state"), "IRI_STATE_DIR"},
		{"relative log file", with(minimal(), "IRI_LOG", "IriLog"), "IRI_LOG"},
		{"bad account attribute", with(minimal(), "IRI_ACCOUNT_ATTRIBUTE", "Project Name"), "IRI_ACCOUNT_ATTRIBUTE"},
		{"bad cores per node", with(minimal(), "IRI_ACCOUNT_CORES_PER_NODE", "-1"), "IRI_ACCOUNT_CORES_PER_NODE"},
		{"bad default allocation", with(minimal(), "IRI_ACCOUNT_DEFAULT_ALLOCATION", "lots"), "IRI_ACCOUNT_DEFAULT_ALLOCATION"},
		{"allocation without hours", with(minimal(), "IRI_ACCOUNT_ALLOCATIONS", "proj"), "IRI_ACCOUNT_ALLOCATIONS"},
		{"allocation negative", with(minimal(), "IRI_ACCOUNT_ALLOCATIONS", "proj:-5"), "IRI_ACCOUNT_ALLOCATIONS"},
		{"allocation twice", with(minimal(), "IRI_ACCOUNT_ALLOCATIONS", "p:1 p:2"), "listed twice"},
		{"zero history limit", with(minimal(), "IRI_ACCOUNT_HISTORY_LIMIT", "0"), "IRI_ACCOUNT_HISTORY_LIMIT"},
		{"bad status store", with(minimal(), "IRI_STATUS_STORE", "sqlite"), "IRI_STATUS_STORE"},
		{"bad pelican url", with(minimal(), "IRI_PELICAN_FEDERATION_URL", "ftp://x"), "IRI_PELICAN_FEDERATION_URL"},
		{"bad purge days", with(minimal(), "IRI_FILESYSTEMS", "s", "IRI_FILESYSTEM_s_ROOT", "/s", "IRI_FILESYSTEM_s_LOGICAL_NAME", "scratch",
			"IRI_FILESYSTEM_s_PURGE_DAYS", "soon"), "IRI_FILESYSTEM_s_PURGE_DAYS"},
		{"user path outside root", with(minimal(), "IRI_FILESYSTEMS", "home", "IRI_FILESYSTEM_home_ROOT", "/home",
			"IRI_FILESYSTEM_home_USER_PATH", "/data/%u"), "IRI_FILESYSTEM_home_USER_PATH"},
		{"user path escapes root", with(minimal(), "IRI_FILESYSTEMS", "home", "IRI_FILESYSTEM_home_ROOT", "/home",
			"IRI_FILESYSTEM_home_USER_PATH", "/home/../etc"), "IRI_FILESYSTEM_home_USER_PATH"},
		{"user path relative", with(minimal(), "IRI_FILESYSTEMS", "home", "IRI_FILESYSTEM_home_ROOT", "/home",
			"IRI_FILESYSTEM_home_USER_PATH", "%u"), "IRI_FILESYSTEM_home_USER_PATH"},
		{"user path bad substitution", with(minimal(), "IRI_FILESYSTEMS", "home", "IRI_FILESYSTEM_home_ROOT", "/home",
			"IRI_FILESYSTEM_home_USER_PATH", "/home/%g/%u"), "IRI_FILESYSTEM_home_USER_PATH"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := FromParams(tc.p)
			if err == nil {
				t.Fatalf("accepted")
			}
			if !strings.Contains(err.Error(), tc.knob) {
				t.Errorf("error %q does not mention %s", err, tc.knob)
			}
		})
	}
}

func TestErrorListsEveryProblem(t *testing.T) {
	_, err := FromParams(params{"IRI_BACKEND": "x", "IRI_STATE_DIR": "rel"})
	cerr, ok := err.(*Error)
	if !ok {
		t.Fatalf("error %T %v", err, err)
	}
	// backend, facility name, short name, state dir
	if len(cerr.Problems) != 4 {
		t.Errorf("problems = %q", cerr.Problems)
	}
}

func TestValidConfigurations(t *testing.T) {
	ce := with(minimal(),
		"IRI_BACKEND", "ce", "IRI_TOPOLOGY", "remote", "IRI_SCHEDD_ADDRESS", "<1.2.3.4:9619>",
		"IRI_COMPUTE_RESOURCES", "cpu, gpu", "IRI_COMPUTE_cpu_QUEUE", "batch", "IRI_COMPUTE_GPU_QUEUE", "gpu",
		"IRI_FILESYSTEMS", "scratch", "IRI_FILESYSTEM_scratch_ROOT", "/scratch/",
		"IRI_PUBLIC_URL", "https://gw.example.org/rig/external/site/",
		"IRI_AUTH_PROVIDERS", "ci", "IRI_AUTH_ci_TYPE", "OIDC", "IRI_AUTH_ci_ISSUER", "https://cilogon.org", "IRI_AUTH_ci_AUDIENCE", "https://iri.example.org", "IRI_AUTH_ci_MAPFILE", "/m",
		"IRI_ACCOUNT_SOURCE", "Slurm",
		"IRI_ISSUER_AUDIENCE", "ce.example.org:9619",
	)
	c, err := FromParams(ce)
	if err != nil {
		t.Fatal(err)
	}
	if c.Backend != BackendCE || c.Topology != TopologyRemote || len(c.Compute) != 2 || c.Compute[1].Queue != "gpu" {
		t.Errorf("%+v", c)
	}
	if c.Filesystems[0].Root != "/scratch" || c.Filesystems[0].LogicalName != "scratch" {
		t.Errorf("filesystem %+v", c.Filesystems[0])
	}
	if c.PublicURL != "https://gw.example.org/rig/external/site" {
		t.Errorf("public url %q", c.PublicURL)
	}
	if c.AuthProviders[0].Type != AuthOIDC || c.AccountSource != AccountSlurm {
		t.Errorf("auth %+v account %s", c.AuthProviders, c.AccountSource)
	}
	if got := c.AuthProviders[0].Knob("JWKS_URL"); got != "IRI_AUTH_ci_JWKS_URL" {
		t.Errorf("Knob = %s", got)
	}
}

func TestResourceIDs(t *testing.T) {
	id := ResourceID("chtc", KindCompute, "pool")
	u, err := uuid.Parse(id)
	if err != nil {
		t.Fatal(err)
	}
	if u.Version() != 5 {
		t.Errorf("version %d", u.Version())
	}
	if id != ResourceID("CHTC", KindCompute, "Pool") {
		t.Error("ids depend on case")
	}
	if id == ResourceID("chtc", KindFilesystem, "pool") {
		t.Error("compute and filesystem of one name share an id")
	}
	if id == ResourceID("osg", KindCompute, "pool") {
		t.Error("facilities share an id")
	}
	if SiteID("chtc", "pool") == id || FacilityID("chtc") == id {
		t.Error("site or facility id collides with a resource id")
	}
	// Golden: changing the namespace or the derivation changes every
	// published id.
	if id != "376d8b97-be9d-50d5-af5b-66b1946b4f3e" {
		t.Errorf("ResourceID = %s", id)
	}
}

func TestSplitLocation(t *testing.T) {
	for in, want := range map[string][3]string{
		"":                             {},
		"Madison":                      {"Madison", "", ""},
		"Madison, WI":                  {"Madison", "WI", ""},
		"Madison, WI, United States":   {"Madison", "WI", "United States"},
		"Lab 3, Madison, WI, USA":      {"Lab 3, Madison", "WI", "USA"},
		" Batavia ,  IL ":              {"Batavia", "IL", ""},
		"Upton, New York, USA, Earth?": {"Upton, New York", "USA", "Earth?"},
	} {
		l, s, c := splitLocation(in)
		if [3]string{l, s, c} != want {
			t.Errorf("splitLocation(%q) = %q %q %q, want %q", in, l, s, c, want)
		}
	}
}

func TestConfinementWarnings(t *testing.T) {
	dir := t.TempDir()
	mi := filepath.Join(dir, "mountinfo")
	content := "22 1 0:21 / / rw - ext4 /dev/sda1 rw\n" +
		"40 22 0:35 / /data rw - nfs srv:/d rw\n" +
		"41 40 0:36 / /data/bind\\040mount rw - none /x rw\n" +
		"42 22 0:37 / /home rw - xfs /dev/sdb rw\n"
	if err := os.WriteFile(mi, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	old := mountInfoPath
	mountInfoPath = mi
	t.Cleanup(func() { mountInfoPath = old })

	w := confinementWarnings("data", "/data")
	if len(w) != 1 || !strings.Contains(w[0], "/data/bind mount") {
		t.Errorf("warnings for /data = %q", w)
	}
	if w := confinementWarnings("home", "/home"); len(w) != 0 {
		t.Errorf("warnings for /home = %q (its own mount point is not beneath it)", w)
	}
	if w := confinementWarnings("p", "/proc/self"); len(w) == 0 {
		t.Error("no warning for a root inside /proc")
	}

	c, err := FromParams(with(minimal(), "IRI_FILESYSTEMS", "data", "IRI_FILESYSTEM_data_ROOT", "/data", "IRI_FILESYSTEM_data_LOGICAL_NAME", "project"))
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, w := range c.Warnings {
		found = found || strings.Contains(w, "bind mounts")
	}
	if !found {
		t.Errorf("config warnings %q lack the mount warning", c.Warnings)
	}
}

func TestCatalog(t *testing.T) {
	c, err := FromParams(with(minimal(),
		"IRI_SITE_LOCATION", "Madison, WI",
		"IRI_FACILITY_URL", "https://example.org",
		"IRI_COMPUTE_RESOURCES", "pool",
		"IRI_FILESYSTEMS", "home tmp",
		"IRI_FILESYSTEM_home_ROOT", "/home",
		"IRI_FILESYSTEM_tmp_ROOT", "/tmp", "IRI_FILESYSTEM_tmp_LOGICAL_NAME", "temporary"))
	if err != nil {
		t.Fatal(err)
	}
	lm := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	cat := c.Catalog(lm)
	if cat.Facility.ID != c.Facility.ID || cat.Facility.SupportURI != "https://example.org" || !cat.Facility.LastModified.Equal(lm) {
		t.Errorf("facility %+v", cat.Facility)
	}
	if len(cat.Sites) != 1 || cat.Sites[0].LocalityName != "Madison" || cat.Sites[0].OperatingOrganization != "Test Facility" {
		t.Errorf("sites %+v", cat.Sites)
	}
	if len(cat.Resources) != 3 {
		t.Fatalf("resources %+v", cat.Resources)
	}
	pool, home, tmp := cat.Resources[0], cat.Resources[1], cat.Resources[2]
	if pool.Kind != iri.KindCompute || pool.Type != iri.TypeComputeSystem || pool.SiteID != c.Site.ID {
		t.Errorf("pool %+v", pool)
	}
	if home.Kind != iri.KindFilesystem || home.Type != iri.TypeStorageFilesystem || home.Attributes["tier"] != "urn:doe-iri:storage:tier:home" {
		t.Errorf("home %+v", home)
	}
	if _, ok := tmp.Attributes["tier"]; ok {
		t.Errorf("temporary has no registered tier, got %+v", tmp.Attributes)
	}

	// A Pelican federation is a service:dtn resource with no operations.
	c, err = FromParams(with(minimal(), "IRI_PELICAN_FEDERATION_URL", "osdf://osg-htc.org"))
	if err != nil {
		t.Fatal(err)
	}
	cat = c.Catalog(lm)
	if len(cat.Resources) != 1 {
		t.Fatalf("resources %+v", cat.Resources)
	}
	dtn := cat.Resources[0]
	eps, _ := dtn.Attributes["transfer_endpoints"].([]any)
	if dtn.Type != iri.TypeServiceDTN || dtn.Kind != iri.KindOther || dtn.ID != c.PelicanResourceID() || len(eps) != 1 || eps[0] != "osdf://osg-htc.org" {
		t.Errorf("pelican %+v", dtn)
	}
}

func TestAccountProjectMap(t *testing.T) {
	warned := func(c *Config) bool {
		for _, w := range c.Warnings {
			if strings.HasPrefix(w, "IRI_ACCOUNT_PROJECT_MAP") {
				return true
			}
		}
		return false
	}
	c, err := FromParams(with(minimal(), "IRI_ACCOUNT_SOURCE", "htcondor", "IRI_ACCOUNT_PROJECT_MAP", "/etc/condor/projects.map"))
	if err != nil || c.AccountProjectMap != "/etc/condor/projects.map" || warned(c) {
		t.Errorf("set: %+v %v", c, err)
	}
	for _, kv := range [][]string{
		{"IRI_ACCOUNT_SOURCE", "htcondor"},
		{"IRI_ACCOUNT_SOURCE", "none", "IRI_ACCOUNT_PROJECT_MAP", "/etc/condor/projects.map"},
	} {
		if c, err := FromParams(with(minimal(), kv...)); err != nil || !warned(c) {
			t.Errorf("%q: no warning (%v)", kv, err)
		}
	}
	if _, err := FromParams(with(minimal(), "IRI_ACCOUNT_SOURCE", "htcondor", "IRI_ACCOUNT_PROJECT_MAP", "projects.map")); err == nil {
		t.Error("a relative path was accepted")
	}
}

// TestMappingURLReplacesMapFiles: a provider with MAPPING_URL needs no
// mapfile or project map.
func TestMappingURLReplacesMapFiles(t *testing.T) {
	c, err := FromParams(with(minimal(), "IRI_AUTH_PROVIDERS", "ci kc",
		"IRI_AUTH_ci_TYPE", "oidc", "IRI_AUTH_ci_ISSUER", "https://cilogon.org", "IRI_AUTH_ci_AUDIENCE", "a",
		"IRI_AUTH_ci_MAPPING_URL", "https://mapper.example.com/map",
		"IRI_AUTH_kc_TYPE", "amsc_keycard", "IRI_AUTH_kc_ISSUER", "https://keycard.example.com", "IRI_AUTH_kc_AUDIENCE", "a",
		"IRI_AUTH_kc_MAPPING_URL", "https://mapper.example.com/map"))
	if err != nil {
		t.Fatal(err)
	}
	if len(c.AuthProviders) != 2 || c.AuthProviders[0].MappingURL == "" || c.AuthProviders[1].MappingURL == "" {
		t.Fatalf("%+v", c.AuthProviders)
	}
}
