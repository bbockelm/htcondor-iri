package selftest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/htcondor/golang-htcondor/webapi/dbmirror"

	"github.com/bbockelm/htcondor-iri/backend/cecompute"
	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/store"
)

// params is a config.Params from a map, matched without case.
type params map[string]string

func (p params) Get(key string) (string, bool) {
	for k, v := range p {
		if strings.EqualFold(k, key) {
			return v, true
		}
	}
	return "", false
}

func (p params) keys() []string {
	out := make([]string, 0, len(p))
	for k := range p {
		out = append(out, k)
	}
	return out
}

func knobs(kv ...string) params {
	p := params{"IRI_FACILITY_NAME": "Example Facility", "IRI_FACILITY_SHORT_NAME": "example"}
	for i := 0; i+1 < len(kv); i += 2 {
		p[kv[i]] = kv[i+1]
	}
	return p
}

func load(t *testing.T, p params) *config.Config {
	t.Helper()
	c, err := config.FromParams(p)
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	return c
}

// want asserts that the report holds exactly one result for group/check
// with status s whose reason contains sub, and returns it.
func want(t *testing.T, r *Report, group, check string, s Status, sub string) Result {
	t.Helper()
	res := r.Find(group, check)
	if len(res) == 0 {
		t.Fatalf("no %s/%s result; report:\n%s", group, check, text(r))
	}
	for _, x := range res {
		if x.Status == s && strings.Contains(x.Reason, sub) {
			return x
		}
	}
	t.Fatalf("%s/%s: want %s containing %q; report:\n%s", group, check, s, sub, text(r))
	return Result{}
}

func text(r *Report) string {
	var b bytes.Buffer
	_ = r.WriteText(&b)
	return b.String()
}

type fakeSchedd struct {
	user          string
	pingErr       error
	name, version string
	verErr        error
	vals          map[string]string
	valErr        error
}

func (f *fakeSchedd) Ping(context.Context) (string, error) { return f.user, f.pingErr }
func (f *fakeSchedd) Version(context.Context) (string, string, error) {
	return f.name, f.version, f.verErr
}

func (f *fakeSchedd) ConfigVal(_ context.Context, name string) (string, bool, error) {
	if f.valErr != nil {
		return "", false, f.valErr
	}
	v, ok := f.vals[name]
	return v, ok, nil
}

func goodSchedd() *fakeSchedd {
	return &fakeSchedd{
		user: "condor@example.org", name: "ap.example.org", version: "$CondorVersion: 25.0.0 $",
		vals: ownerVals(map[string]string{
			"SCHEDD_JOB_QUEUE_LOG_FLUSH_DELAY": "1",
			"START_LOCAL_UNIVERSE":             docStartLocal,
		}),
	}
}

// docStartLocal is the expression docs/operating/ce.md gives.
const docStartLocal = `TARGET.IriTask =?= true && TARGET.Cmd =?= "/usr/sbin/htcondor-iri" && TARGET.TransferExecutable =?= false && TARGET.Arguments =?= undefined && regexp("^fsop [a-z]+$", TARGET.Args ?: "")`

// offhostStartLocal is the expression docs/operating/offhost.md gives a CE.
const offhostStartLocal = `TARGET.Cmd =?= "/usr/sbin/htcondor-iri" && TARGET.TransferExecutable =?= false && TARGET.Arguments =?= undefined && ((TARGET.IriTask =?= true && regexp("^fsop [a-z]+$", TARGET.Args ?: "")) || (TARGET.IriRouteCheck =?= true && regexp("^ce-route (match|route)$", TARGET.Args ?: "")))`

type fakeMirror struct {
	info    dbmirror.Info
	discErr error
	openErr error
}

func (f *fakeMirror) Discover(context.Context) (*dbmirror.Info, error) {
	if f.discErr != nil {
		return nil, f.discErr
	}
	i := f.info
	return &i, nil
}
func (f *fakeMirror) Open(context.Context) error { return f.openErr }

func goodMirror() *fakeMirror {
	return &fakeMirror{info: dbmirror.Info{
		Name: "htcondordb@ap.example.org", Address: "<127.0.0.1:9618>",
		Syncing: true, JobQueueReported: true, MirroredScheddName: "ap.example.org",
		JobQueueSecondsSync: 2, JobQueueCaughtUp: true,
	}}
}

// noHost is an Env whose host commands, files and network all fail, so
// a check that reaches for one it was not given shows up as a failure.
func noHost(cfg *config.Config) Env {
	return Env{
		Config: cfg,
		Run: func(context.Context, string, ...string) ([]byte, error) {
			return nil, errors.New("no commands in tests")
		},
		LookPath: func(string) (string, error) { return "", errors.New("not found") },
		Stat:     func(string) (fs.FileInfo, error) { return nil, fs.ErrNotExist },
		ReadFile: func(string) ([]byte, error) { return nil, fs.ErrNotExist },
	}
}

func TestConfigLoadError(t *testing.T) {
	_, err := config.FromParams(knobs("IRI_BACKEND", "XX", "IRI_TOPOLOGY", "nowhere"))
	if err == nil {
		t.Fatal("want a configuration error")
	}
	r := Run(context.Background(), Env{ConfigErr: err})
	if n := len(r.Find("config", "knob")); n != 2 {
		t.Fatalf("want 2 knob failures, got %d:\n%s", n, text(r))
	}
	if len(r.Results) != 2 || !r.Failed() {
		t.Errorf("only the configuration is checked when it does not load:\n%s", text(r))
	}

	r = Run(context.Background(), Env{ConfigErr: os.ErrPermission})
	want(t, r, "config", "load", Fail, "permission denied")
}

func TestUnknownAndDeprecatedKnobs(t *testing.T) {
	p := knobs(
		"IRI_FILESYSTEMS", "home",
		"IRI_FILESYSTEM_home_ROOT", t.TempDir(),
		"IRI_FILESYSTEM_scratch_ROOT", "/scratch", // not listed
		"IRI_PUBLC_URL", "https://iri.example.org", // misspelled
		"IRI_FROBNICATE", "1", // nothing close
		"IRI_DEBUG", "D_FULLDEBUG", // condor_master's, for the daemon named IRI
		"IRI_OLD_KNOB", "x",
	)
	config.DeprecatedKnobs["IRI_OLD_KNOB"] = "use IRI_NEW_KNOB"
	t.Cleanup(func() { delete(config.DeprecatedKnobs, "IRI_OLD_KNOB") })
	cfg := load(t, p)
	r := &Report{}
	e := Env{Config: cfg, Keys: p.keys()}
	checkConfig(r, &e)

	unknown := r.Find("config", "unknown-knob")
	if len(unknown) != 3 {
		t.Fatalf("want 3 unknown knobs, got %d:\n%s", len(unknown), text(r))
	}
	got := map[string]Result{}
	for _, u := range unknown {
		got[strings.Fields(u.Reason)[0]] = u
	}
	if u := got["IRI_FILESYSTEM_scratch_ROOT"]; !strings.Contains(u.Reason, `IRI_FILESYSTEMS does not list "scratch"`) {
		t.Errorf("unlisted entry: %+v", u)
	}
	if u := got["IRI_PUBLC_URL"]; !strings.Contains(u.Fix, "did you mean IRI_PUBLIC_URL?") {
		t.Errorf("misspelling: %+v", u)
	}
	if u := got["IRI_FROBNICATE"]; !strings.Contains(u.Fix, "configuration.md") {
		t.Errorf("unknown: %+v", u)
	}
	want(t, r, "config", "deprecated-knob", Warn, "IRI_OLD_KNOB is deprecated")
	want(t, r, "config", "load", Pass, "backend AP")

	// A knob another knob uses as a macro is read through it.
	p = knobs("IRI_SITE_EXTRA", "x", "IRI_SITE_NAME", "$(IRI_SITE_EXTRA) site")
	r = &Report{}
	e = Env{Config: load(t, p), Keys: p.keys(), RawValue: p.Get}
	checkConfig(r, &e)
	want(t, r, "config", "unknown-knobs", Pass, "all 4 IRI_* knobs")
	r = &Report{}
	e.RawValue = nil
	checkConfig(r, &e)
	want(t, r, "config", "unknown-knob", Warn, "IRI_SITE_EXTRA")

	// IRI_TEST_TOKENS on draws a warning naming who may mint.
	r = &Report{}
	e = Env{Config: load(t, knobs("IRI_TEST_TOKENS", "true"))}
	checkConfig(r, &e)
	want(t, r, "config", "test-tokens", Warn, "a peer on this host")
	r = &Report{}
	e = Env{Config: load(t, knobs("IRI_TEST_TOKENS", "true", "IRI_TEST_TOKENS_LOCAL_ONLY", "false"))}
	checkConfig(r, &e)
	want(t, r, "config", "test-tokens", Warn, "any peer")

	// A clean configuration passes.
	p = knobs("IRI_LISTEN", ":8443", "IRI_DEBUG", "D_ALWAYS")
	r = &Report{}
	e = Env{Config: load(t, p), Keys: p.keys()}
	checkConfig(r, &e)
	want(t, r, "config", "unknown-knobs", Pass, "all 4 IRI_* knobs")
}

func TestKnobsReadCoversProviders(t *testing.T) {
	cfg := load(t, knobs(
		"IRI_AUTH_PROVIDERS", "a b",
		"IRI_AUTH_a_TYPE", "oidc", "IRI_AUTH_a_ISSUER", "https://idp.example.net", "IRI_AUTH_a_AUDIENCE", "x", "IRI_AUTH_a_MAPFILE", "/nonexistent",
		"IRI_AUTH_b_TYPE", "oidc", "IRI_AUTH_b_ISSUER", "https://idp.example.net", "IRI_AUTH_b_AUDIENCE", "x", "IRI_AUTH_b_MAPFILE", "/nonexistent",
	))
	known := KnobsRead(cfg)
	// Provider a's mapfile does not load; b's knobs are still read.
	for _, k := range []string{"IRI_AUTH_A_JWKS_URL", "IRI_AUTH_B_JWKS_URL", "IRI_AUTH_B_LEEWAY", "IRI_PUBLIC_URL", "IRI_TEST_TOKENS"} {
		if !known[k] {
			t.Errorf("%s is not among the knobs read (%d known)", k, len(known))
		}
	}
}

func TestSchedd(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name    string
		backend string
		mod     func(*fakeSchedd)
		check   string
		status  Status
		sub     string
	}{
		{"healthy", "AP", func(*fakeSchedd) {}, "reachable", Pass, "maps the server to condor@example.org"},
		{"version", "AP", func(*fakeSchedd) {}, "version", Pass, "ap.example.org runs $CondorVersion: 25.0.0 $"},
		{"no version", "AP", func(f *fakeSchedd) { f.verErr = errors.New("no ad") }, "version", Warn, "not found"},
		{"refused", "AP", func(f *fakeSchedd) { f.pingErr = errors.New("PERMISSION DENIED") }, "reachable", Fail, "does not answer as condor"},
		{"wrong identity", "AP", func(f *fakeSchedd) { f.user = "htcondor-iri@example.org" }, "identity", Fail, `"htcondor-iri@example.org"`},
		{"flush delay", "AP", func(*fakeSchedd) {}, "flush-delay", Pass, "= 1"},
		{"flush delay unset", "AP", func(f *fakeSchedd) { delete(f.vals, "SCHEDD_JOB_QUEUE_LOG_FLUSH_DELAY") }, "flush-delay", Warn, "unset"},
		{"flush delay high", "AP", func(f *fakeSchedd) { f.vals["SCHEDD_JOB_QUEUE_LOG_FLUSH_DELAY"] = "5" }, "flush-delay", Warn, "up to 5 s late"},
		{"config val refused", "AP", func(f *fakeSchedd) { f.valErr = errors.New("DENIED") }, "flush-delay", Warn, "could not ask"},
		{"local: doc expression", "CE", func(*fakeSchedd) {}, "local-universe", Pass, "refuses other local-universe jobs"},
		{"local: AP default", "AP", func(f *fakeSchedd) { delete(f.vals, "START_LOCAL_UNIVERSE") }, "local-universe", Pass, "as an AP normally does"},
		{"local: CE default", "CE", func(f *fakeSchedd) { delete(f.vals, "START_LOCAL_UNIVERSE") }, "local-universe", Fail, "admits any local-universe job"},
		{"local: CE ships false", "CE", func(f *fakeSchedd) { f.vals["START_LOCAL_UNIVERSE"] = "false" }, "local-universe", Fail, "does not admit the server's task jobs"},
		{"local: other path", "CE", func(f *fakeSchedd) {
			f.vals["START_LOCAL_UNIVERSE"] = strings.ReplaceAll(docStartLocal, "/usr/sbin/", "/usr/bin/")
		}, "local-universe", Fail, "IRI_TASK_EXECUTABLE is /usr/sbin/htcondor-iri"},
		{"local: off-host CE, co-located expression", "CE-REMOTE", func(*fakeSchedd) {}, "local-universe", Fail, "not route-check jobs"},
		{"local: off-host CE", "CE-REMOTE", func(f *fakeSchedd) { f.vals["START_LOCAL_UNIVERSE"] = offhostStartLocal }, "local-universe", Pass, "task and route-check jobs"},
		{"local: does not parse", "AP", func(f *fakeSchedd) { f.vals["START_LOCAL_UNIVERSE"] = "TARGET.(" }, "local-universe", Fail, "does not parse"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			kv := []string{"IRI_BACKEND", c.backend}
			if c.backend == "CE-REMOTE" {
				kv = []string{"IRI_BACKEND", "CE", "IRI_TOPOLOGY", "REMOTE", "IRI_SCHEDD_NAME", "ce.example.net",
					"IRI_ISSUER_URL", "https://iri.example.org/issuer", "IRI_ISSUER_AUDIENCE", "ANY"}
			}
			if strings.HasPrefix(c.backend, "CE") {
				kv = append(kv, "IRI_COMPUTE_RESOURCES", "cpu", "IRI_COMPUTE_cpu_QUEUE", "batch")
			}
			f := goodSchedd()
			c.mod(f)
			r := &Report{}
			e := noHost(load(t, knobs(kv...)))
			e.Schedd = f
			e.defaults()
			checkSchedd(ctx, r, &e)
			res := want(t, r, "schedd", c.check, c.status, c.sub)
			if c.status != Pass && res.Fix == "" {
				t.Errorf("%s has no fix", c.status)
			}
		})
	}
}

func TestNoConnection(t *testing.T) {
	e := noHost(load(t, knobs()))
	e.ConnErr = errors.New("no signing key")
	r := &Report{}
	e.defaults()
	checkBackend(context.Background(), r, &e)
	want(t, r, "schedd", "reachable", Fail, "no signing key")
	want(t, r, "htcondordb", "reachable", Fail, "no signing key")
}

func TestMirror(t *testing.T) {
	cases := []struct {
		name   string
		mod    func(*fakeMirror)
		check  string
		status Status
		sub    string
	}{
		{"healthy", func(*fakeMirror) {}, "reachable", Pass, "answers"},
		{"mirrors", func(*fakeMirror) {}, "mirror", Pass, "mirrors ap.example.org"},
		{"caught up", func(*fakeMirror) {}, "lag", Pass, "2s ago"},
		{"absent", func(f *fakeMirror) { f.discErr = errors.New("no ad") }, "reachable", Fail, "not found"},
		{"refused", func(f *fakeMirror) { f.openErr = errors.New("DENIED") }, "reachable", Fail, "refuses a session"},
		{"not syncing", func(f *fakeMirror) { f.info.Syncing = false }, "mirror", Fail, "does not report mirroring"},
		{"other schedd", func(f *fakeMirror) { f.info.MirroredScheddName = "other.example.net" }, "mirror", Fail, "not this deployment's schedd ap.example.org"},
		{"old htcondordb", func(f *fakeMirror) { f.info.MirroredScheddName = "" }, "mirror", Warn, "does not say"},
		{"stale", func(f *fakeMirror) { f.info.JobQueueSecondsSync = 120 }, "lag", Warn, "2m0s ago"},
		{"behind", func(f *fakeMirror) {
			f.info.JobQueueCaughtUp, f.info.JobQueueLagReported, f.info.JobQueueLagBytes = false, true, 4096
		}, "lag", Warn, "4096 bytes"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m := goodMirror()
			c.mod(m)
			e := noHost(load(t, knobs()))
			e.Schedd, e.Mirror = goodSchedd(), m
			e.defaults()
			r := &Report{}
			checkMirror(context.Background(), r, &e)
			want(t, r, "htcondordb", c.check, c.status, c.sub)
		})
	}
}

// fakeRoutes routes by the probe job's queue: "slurm" goes to BLAHP
// Slurm, "pool" to an HTCondor pool, anything else matches no route.
type fakeRoutes struct{ err error }

func (f fakeRoutes) Match(_ context.Context, ad *classad.ClassAd) (cecompute.RouteMatch, error) {
	if f.err != nil {
		return cecompute.RouteMatch{}, f.err
	}
	q, _ := ad.EvaluateAttrString("queue")
	m := cecompute.RouteMatch{Routes: []string{"Slurm", "Pool"}}
	switch q {
	case "slurm":
		m.Route = "Slurm"
	case "pool":
		m.Route = "Pool"
	}
	return m, nil
}

func (f fakeRoutes) Route(_ context.Context, ad *classad.ClassAd) (*classad.ClassAd, error) {
	q, _ := ad.EvaluateAttrString("queue")
	out := classad.New()
	switch q {
	case "slurm":
		out.InsertAttrString("GridResource", "batch slurm")
	case "pool":
		out.InsertAttrString("GridResource", "condor pool-schedd.example.net cm.example.net")
	default:
		return nil, nil
	}
	return out, nil
}

// slurmHost is a CE host with BLAHP's Slurm commands in /opt/slurm/bin.
type slurmHost struct {
	files fstest.MapFS
	sacct string // sacct's output
	ran   []string
}

func newSlurmHost() *slurmHost {
	h := &slurmHost{files: fstest.MapFS{
		"etc/blah.config": {Data: []byte("supported_lrms=slurm\nslurm_binpath=\"/opt/slurm/bin\"\n")},
	}, sacct: "101\n102\n"}
	for _, c := range slurmCommands {
		h.files["opt/slurm/bin/"+c] = &fstest.MapFile{Mode: 0o755}
	}
	return h
}

func (h *slurmHost) env(e *Env) {
	e.Stat = func(p string) (fs.FileInfo, error) { return h.files.Stat(strings.TrimPrefix(p, "/")) }
	e.ReadFile = func(p string) ([]byte, error) { return h.files.ReadFile(strings.TrimPrefix(p, "/")) }
	e.Run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		h.ran = append(h.ran, name+" "+strings.Join(args, " "))
		if _, err := h.files.Stat(strings.TrimPrefix(name, "/")); err != nil {
			return nil, err
		}
		if len(args) == 1 && args[0] == "--version" {
			return []byte("slurm 24.05.1\n"), nil
		}
		if filepath.Base(name) == "sacct" {
			if strings.Contains(h.sacct, "disabled") {
				return []byte(h.sacct), errors.New("exit status 1")
			}
			return []byte(h.sacct), nil
		}
		return nil, errors.New("unexpected command")
	}
}

func ceEnv(t *testing.T, queues ...string) Env {
	kv := []string{"IRI_BACKEND", "CE", "IRI_COMPUTE_RESOURCES", ""}
	var names []string
	for i, q := range queues {
		n := "r" + string(rune('a'+i))
		names = append(names, n)
		kv = append(kv, "IRI_COMPUTE_"+n+"_QUEUE", q)
	}
	kv[3] = strings.Join(names, ",")
	e := noHost(load(t, knobs(kv...)))
	e.Routes = fakeRoutes{}
	e.defaults()
	return e
}

func TestCERoutesAndSlurm(t *testing.T) {
	ctx := context.Background()

	t.Run("healthy", func(t *testing.T) {
		e := ceEnv(t, "slurm")
		h := newSlurmHost()
		h.env(&e)
		r := &Report{}
		checkCE(ctx, r, &e)
		want(t, r, "ce", "route", Pass, "route Slurm → BLAHP slurm")
		for _, c := range slurmCommands {
			want(t, r, "slurm", c, Pass, "/opt/slurm/bin/"+c+": slurm 24.05.1")
		}
		want(t, r, "slurm", "accounting", Pass, "2 job records")
		if r.Failed() || r.Count(Pass) != 1+len(slurmCommands)+1 {
			t.Errorf("want %d passes and no failures:\n%s", 2+len(slurmCommands), text(r))
		}
	})

	t.Run("sacct missing", func(t *testing.T) {
		e := ceEnv(t, "slurm")
		h := newSlurmHost()
		delete(h.files, "opt/slurm/bin/sacct")
		h.env(&e)
		r := &Report{}
		checkCE(ctx, r, &e)
		res := want(t, r, "slurm", "sacct", Fail, "sacct is not in /opt/slurm/bin")
		if !strings.Contains(res.Fix, "slurm_binpath") {
			t.Errorf("fix: %q", res.Fix)
		}
		if n := r.Count(Fail); n != 1 {
			t.Errorf("want 1 failure, got %d:\n%s", n, text(r))
		}
	})

	t.Run("accounting disabled", func(t *testing.T) {
		e := ceEnv(t, "slurm")
		h := newSlurmHost()
		h.sacct = "sacct: error: Slurm accounting storage is disabled\n"
		h.env(&e)
		r := &Report{}
		checkCE(ctx, r, &e)
		want(t, r, "slurm", "accounting", Fail, "accounting storage is disabled")
	})

	t.Run("on PATH", func(t *testing.T) {
		e := ceEnv(t, "slurm")
		h := newSlurmHost()
		delete(h.files, "etc/blah.config")
		h.env(&e)
		e.LookPath = func(c string) (string, error) {
			if c == "scancel" {
				return "", errors.New("not found")
			}
			return "/opt/slurm/bin/" + c, nil
		}
		r := &Report{}
		checkCE(ctx, r, &e)
		want(t, r, "slurm", "scancel", Fail, "scancel is not on PATH")
		want(t, r, "slurm", "accounting", Pass, "")
	})

	t.Run("no route", func(t *testing.T) {
		e := ceEnv(t, "gpu")
		r := &Report{}
		checkCE(ctx, r, &e)
		res := want(t, r, "ce", "route", Fail, `queue "gpu"`)
		if !strings.Contains(res.Reason, "Slurm, Pool") {
			t.Errorf("reason does not list the routes: %q", res.Reason)
		}
	})

	t.Run("route tool broken", func(t *testing.T) {
		e := ceEnv(t, "slurm")
		e.Routes = fakeRoutes{err: errors.New("exec: condor_job_router_info: not found")}
		r := &Report{}
		checkCE(ctx, r, &e)
		want(t, r, "ce", "router-tool", Fail, "not found")
	})

	t.Run("condor route", func(t *testing.T) {
		e := ceEnv(t, "pool")
		var asked []string
		e.Collector = func(_ context.Context, pool, schedd string) error {
			asked = append(asked, schedd+"@"+pool)
			return nil
		}
		r := &Report{}
		checkCE(ctx, r, &e)
		want(t, r, "condor", "pool-schedd", Pass, "pool-schedd.example.net is in the collector cm.example.net")
		if len(asked) != 1 {
			t.Errorf("collector asked %d times", len(asked))
		}
		e.Collector = func(context.Context, string, string) error { return errors.New("no such schedd") }
		r = &Report{}
		checkCE(ctx, r, &e)
		want(t, r, "condor", "pool-schedd", Fail, "no such schedd")
	})

	t.Run("off-host", func(t *testing.T) {
		e := noHost(load(t, knobs("IRI_BACKEND", "CE", "IRI_TOPOLOGY", "REMOTE", "IRI_SCHEDD_NAME", "ce.example.net",
			"IRI_ISSUER_URL", "https://iri.example.org/issuer", "IRI_ISSUER_AUDIENCE", "ANY",
			"IRI_COMPUTE_RESOURCES", "ra", "IRI_COMPUTE_ra_QUEUE", "slurm")))
		e.Routes = fakeRoutes{}
		e.defaults()
		r := &Report{}
		checkCE(ctx, r, &e)
		want(t, r, "ce", "route", Pass, "BLAHP slurm")
		want(t, r, "ce", "batch-system", Skip, "on the CE's host")
		if len(r.Find("slurm", "sacct")) != 0 {
			t.Errorf("off-host ran this host's Slurm commands:\n%s", text(r))
		}
		e.Routes = fakeRoutes{err: errors.New("held: START_LOCAL_UNIVERSE")}
		r = &Report{}
		checkCE(ctx, r, &e)
		res := want(t, r, "ce", "router-tool", Fail, "held")
		if !strings.Contains(res.Fix, "route check is a local-universe job") {
			t.Errorf("fix: %q", res.Fix)
		}
	})
}

func TestFilesystems(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	exe := filepath.Join(t.TempDir(), "htcondor-iri")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	mk := func(t *testing.T, kv ...string) Env {
		e := noHost(load(t, knobs(append([]string{"IRI_FILESYSTEMS", "home", "IRI_TASK_EXECUTABLE", exe}, kv...)...)))
		e.Stat = os.Stat
		e.Version = "1.2.3"
		e.Run = func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == exe && len(args) == 1 && args[0] == "version" {
				return []byte("htcondor-iri 1.2.3\n"), nil
			}
			return nil, errors.New("unexpected")
		}
		e.defaults()
		return e
	}

	e := mk(t, "IRI_FILESYSTEM_home_ROOT", root)
	r := &Report{}
	checkFilesystems(ctx, r, &e)
	want(t, r, "filesystem", "home", Pass, "root "+root+" exists")
	want(t, r, "filesystem", "task-executable", Pass, "htcondor-iri 1.2.3")

	e = mk(t, "IRI_FILESYSTEM_home_ROOT", filepath.Join(root, "missing"))
	r = &Report{}
	checkFilesystems(ctx, r, &e)
	want(t, r, "filesystem", "home", Fail, "no such file")

	e = mk(t, "IRI_FILESYSTEM_home_ROOT", exe)
	r = &Report{}
	checkFilesystems(ctx, r, &e)
	want(t, r, "filesystem", "home", Fail, "is not a directory")

	// A root with /proc beneath it carries the configuration's warning.
	e = mk(t, "IRI_FILESYSTEM_home_ROOT", root)
	e.Config.Warnings = append(e.Config.Warnings, "IRI_FILESYSTEM_home_ROOT: /proc is beneath "+root+"; os.Root does not stop /proc paths")
	r = &Report{}
	checkFilesystems(ctx, r, &e)
	want(t, r, "filesystem", "home", Warn, "/proc is beneath")

	e = mk(t, "IRI_FILESYSTEM_home_ROOT", root)
	e.Version = "9.9.9"
	r = &Report{}
	checkFilesystems(ctx, r, &e)
	want(t, r, "filesystem", "task-executable", Warn, `this program is "htcondor-iri 9.9.9"`)

	e = mk(t, "IRI_FILESYSTEM_home_ROOT", root)
	e.Config.Tasks.Executable = filepath.Join(root, "nope")
	r = &Report{}
	checkFilesystems(ctx, r, &e)
	want(t, r, "filesystem", "task-executable", Fail, "no such file")

	e = mk(t, "IRI_FILESYSTEM_home_ROOT", root)
	e.Config.Tasks.Executable = root
	r = &Report{}
	checkFilesystems(ctx, r, &e)
	want(t, r, "filesystem", "task-executable", Fail, "not an executable file")
}

func TestReportOutput(t *testing.T) {
	r := &Report{}
	r.Pass("g", "a", "fine")
	r.Warn("g", "b", "do this", "hmm %d", 1)
	r.Fail("g", "c", "do that", "bad")
	r.Skip("g", "d", "n/a")
	if !r.Failed() || r.Count(Pass) != 1 || r.Count(Warn) != 1 || r.Count(Fail) != 1 || r.Count(Skip) != 1 {
		t.Fatalf("counts wrong:\n%s", text(r))
	}
	out := text(r)
	for _, s := range []string{"PASS  g", "WARN  g           b                   hmm 1", "fix: do that", "4 checks: 1 passed, 1 warnings, 1 failed, 1 skipped"} {
		if !strings.Contains(out, s) {
			t.Errorf("text lacks %q:\n%s", s, out)
		}
	}
	var buf bytes.Buffer
	if err := r.WriteJSON(&buf); err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Results []Result       `json:"results"`
		Summary map[string]int `json:"summary"`
	}
	if err := json.Unmarshal(buf.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Results) != 4 || doc.Summary["fail"] != 1 || doc.Summary["total"] != 4 || doc.Results[2].Fix != "do that" {
		t.Errorf("JSON: %s", buf.String())
	}
}

// ownerVals adds UID_DOMAIN and every iri_* table's owner, condor's.
func ownerVals(m map[string]string) map[string]string {
	m["UID_DOMAIN"] = "example.org"
	for _, t := range store.OwnedTables {
		m[store.OwnerKnob(t)] = "condor@example.org"
	}
	return m
}

func TestTableOwners(t *testing.T) {
	cases := []struct {
		name   string
		mod    func(*fakeSchedd)
		status Status
		sub    string
	}{
		{"owned", func(*fakeSchedd) {}, Pass, "the 7 iri_* tables are owned by condor@example.org"},
		{"service table not owned", func(f *fakeSchedd) { delete(f.vals, "HTCONDORDB_TABLE_IRI_SERVICE_OWNER") }, Fail, "iri_service"},
		{"another owner", func(f *fakeSchedd) { f.vals["HTCONDORDB_TABLE_IRI_EVENTS_OWNER"] = "alice@example.org" }, Fail, "alice@example.org"},
		{"cannot ask", func(f *fakeSchedd) { f.valErr = errors.New("DENIED") }, Warn, "could not ask"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := goodSchedd()
			c.mod(s)
			e := noHost(load(t, knobs()))
			e.Schedd = s
			e.defaults()
			r := &Report{}
			checkTableOwners(context.Background(), r, &e)
			res := want(t, r, "htcondordb", "table-owners", c.status, c.sub)
			if c.status != Pass && !strings.Contains(res.Fix, "HTCONDORDB_TABLE_") && c.name != "another owner" {
				t.Errorf("fix %q does not give the knob lines", res.Fix)
			}
		})
	}
	// Without a schedd: the lines to add.
	e := noHost(load(t, knobs()))
	e.defaults()
	r := &Report{}
	checkTableOwners(context.Background(), r, &e)
	if res := want(t, r, "htcondordb", "table-owners", Warn, "cannot be asked"); !strings.Contains(res.Fix, "HTCONDORDB_TABLE_IRI_SERVICE_OWNER = condor@$(UID_DOMAIN)") {
		t.Errorf("fix %q", res.Fix)
	}
}
