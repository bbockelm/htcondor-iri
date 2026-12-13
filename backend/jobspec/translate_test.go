package jobspec

import (
	"encoding/json"
	"errors"
	"net/http"
	"os/exec"
	"reflect"
	"strings"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
	htcondor "github.com/htcondor/golang-htcondor"

	"github.com/bbockelm/htcondor-iri/api"
	"github.com/bbockelm/htcondor-iri/iri"
)

func ptr[T any](v T) *T { return &v }

func baseOpts() Options {
	return Options{
		ResourceID:       "res-1",
		User:             "alice",
		Roots:            []string{"/tmp", "/home"},
		QueueNames:       []string{"debug", "default"},
		AccountAttribute: "ProjectName",
		Accounts:         []string{"interactive", "Grp_X"},
		Exclusive:        ExclusiveIgnore,
		CustomAttributes: map[string]string{"constraint": "IriConstraint"},
	}
}

// adFor runs the submission through golang-htcondor's own submit engine,
// the one Schedd.Submit uses, and applies Exact as the backend's edit
// would. What it returns is the job ad the schedd would hold.
func adFor(t *testing.T, sub *Submission) *classad.ClassAd {
	t.Helper()
	sf, err := htcondor.ParseSubmitFile(strings.NewReader(sub.File))
	if err != nil {
		t.Fatalf("submit file refused by the parser: %v\n%s", err, sub.File)
	}
	ad, err := sf.MakeJobAd(htcondor.JobID{Cluster: 7, Proc: 0}, nil)
	if err != nil {
		t.Fatalf("MakeJobAd: %v\n%s", err, sub.File)
	}
	// golang-htcondor sends each attribute as its new-syntax unparse and
	// the schedd parses it in the old syntax: string literals as
	// ParseOldString reads them.
	for _, name := range ad.GetAttributes() {
		e, _ := ad.Lookup(name)
		if lit := e.String(); strings.HasPrefix(lit, `"`) {
			if v, ok := ParseOldString(lit); ok {
				ad.InsertAttrString(name, v)
			}
		}
	}
	for k, v := range sub.Exact {
		// Literal is what the backend sends; the schedd reads it back.
		lit, ok := Literal(v)
		if !ok {
			t.Fatalf("Literal(%q) refused", v)
		}
		got, ok := ParseOldString(lit)
		if !ok {
			t.Fatalf("Literal(%q) = %s does not parse", v, lit)
		}
		ad.InsertAttrString(k, got)
	}
	return ad
}

func str(t *testing.T, ad *classad.ClassAd, attr string) string {
	t.Helper()
	v, ok := ad.EvaluateAttrString(attr)
	if !ok {
		t.Fatalf("%s is not a string on the ad", attr)
	}
	return v
}

func num(t *testing.T, ad *classad.ClassAd, attr string) int64 {
	t.Helper()
	v, ok := ad.EvaluateAttrInt(attr)
	if !ok {
		t.Fatalf("%s is not an integer on the ad", attr)
	}
	return v
}

// splitV2 is HTCondor's ArgList::AppendArgsV2Raw, as golang-htcondor's
// splitArgsV2 implements it: the starter's reading of Arguments.
func splitV2(raw string) []string {
	var args []string
	var buf strings.Builder
	parsed := false
	for i := 0; i < len(raw); i++ {
		switch raw[i] {
		case '\'':
			parsed = true
			for i++; i < len(raw); i++ {
				if raw[i] != '\'' {
					buf.WriteByte(raw[i])
					continue
				}
				if i+1 < len(raw) && raw[i+1] == '\'' {
					buf.WriteByte('\'')
					i++
					continue
				}
				break
			}
		case ' ', '\t', '\n', '\r':
			if parsed {
				args = append(args, buf.String())
				buf.Reset()
				parsed = false
			}
		default:
			parsed = true
			buf.WriteByte(raw[i])
		}
	}
	if parsed {
		args = append(args, buf.String())
	}
	return args
}

func toolkitSpec() api.JobSpec {
	return api.JobSpec{
		Executable: ptr("/bin/echo"),
		Arguments:  &[]string{"Hello AmSC"},
		Directory:  ptr("/tmp"),
		StdoutPath: ptr("iri_test_stdout.log"),
		StderrPath: ptr("iri_test_stderr.log"),
		Resources: &api.ResourceSpec{
			NodeCount: ptr(1), ProcessCount: ptr(1), ProcessesPerNode: ptr(1), CpuCoresPerProcess: ptr(1),
			ExclusiveNodeUse: ptr(false), Memory: ptr(268435456),
		},
		Attributes: &api.JobAttributes{Duration: ptr(600), QueueName: ptr("debug"), Account: ptr("interactive")},
	}
}

const notebookScript = `
set -euo pipefail
echo "=== IRI compute smoke test ==="
echo "UTC now: $(date -u '+%Y-%m-%dT%H:%M:%SZ')"
echo "Hostname: $(hostname)" $$ $(Cluster) \back\
{
  env | sort
} > "/tmp/log"
`

func TestToolkitSpec(t *testing.T) {
	sub, err := Translate(toolkitSpec(), baseOpts())
	if err != nil {
		t.Fatal(err)
	}
	if sub.Exact != nil || strings.Contains(sub.File, "hold") {
		t.Errorf("a plain spec needs no post-submit edit: exact=%v\n%s", sub.Exact, sub.File)
	}
	ad := adFor(t, sub)
	checks := map[string]string{
		"Cmd": "/bin/echo", "Iwd": "/tmp", "Out": "/tmp/iri_test_stdout.log", "Err": "/tmp/iri_test_stderr.log",
		"ProjectName": "interactive", AttrIriResource: "res-1", AttrIriRequestHash: sub.Hash,
	}
	for k, want := range checks {
		if got := str(t, ad, k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	if got := splitV2(str(t, ad, "Arguments")); !reflect.DeepEqual(got, []string{"Hello AmSC"}) {
		t.Errorf("arguments = %q", got)
	}
	for k, want := range map[string]int64{"RequestCpus": 1, "RequestMemory": 256, "AllowedExecuteDuration": 600, "JobStatus": JobIdle, "JobUniverse": 5} {
		if got := num(t, ad, k); got != want {
			t.Errorf("%s = %d, want %d", k, got, want)
		}
	}
	if b, _ := ad.EvaluateAttrBool("TransferExecutable"); b {
		t.Error("an absolute executable must not be transferred")
	}
	if b, _ := ad.EvaluateAttrBool(AttrIriJob); !b {
		t.Error("IriJob is not true")
	}
	spec, err := DecodeSpec(str(t, ad, AttrIriJobSpec))
	if err != nil || !reflect.DeepEqual(*spec, toolkitSpec()) {
		t.Errorf("IriJobSpec does not round-trip: %v %+v", err, spec)
	}
	if len(sub.Notes) != 0 {
		t.Errorf("notes = %v", sub.Notes)
	}
}

func TestNotebookSpec(t *testing.T) {
	spec := api.JobSpec{
		Executable:         ptr("bash"),
		Arguments:          &[]string{"-lc", notebookScript},
		Directory:          ptr("/home/alice/work"),
		Name:               ptr(`iri-v2-test "job"`),
		InheritEnvironment: ptr(true),
		Environment:        &map[string]string{},
		StdoutPath:         ptr("/home/alice/work/out.log"),
		Resources: &api.ResourceSpec{
			NodeCount: ptr(2), ProcessCount: ptr(1), ProcessesPerNode: ptr(1), CpuCoresPerProcess: ptr(1),
			ExclusiveNodeUse: ptr(true), Memory: ptr(268435456),
		},
		Attributes: &api.JobAttributes{Duration: ptr(600), QueueName: ptr("default"), CustomAttributes: &map[string]string{}},
	}
	_, err := Translate(spec, baseOpts())
	wantRefusal(t, err, http.StatusNotImplemented, "resources.node_count")

	spec.Resources.NodeCount = ptr(1)
	sub, err := Translate(spec, baseOpts())
	if err != nil {
		t.Fatal(err)
	}
	ad := adFor(t, sub)
	if got := str(t, ad, "Cmd"); got != "/bin/sh" {
		t.Errorf("Cmd = %q, want /bin/sh to decode a script with line breaks", got)
	}
	if got := runArgv(t, ad); !reflect.DeepEqual(got, []string{"bash", "-lc", notebookScript}) {
		t.Errorf("arguments do not round-trip:\n%q", got)
	}
	if got := str(t, ad, "JobBatchName"); got != `iri-v2-test "job"` {
		t.Errorf("JobBatchName = %q", got)
	}
	if _, ok := sub.Exact["Arguments"]; !ok {
		t.Error("a multi-line script must go through Exact")
	}
	if num(t, ad, "JobStatus") != JobHeld {
		t.Error("a submission with Exact attributes must be submitted on hold")
	}
	if b, _ := ad.EvaluateAttrBool(AttrIriPending); !b {
		t.Error("IriPending is not set")
	}
	notes := strings.Join(sub.Notes, "\n")
	for _, f := range []string{"resources.exclusive_node_use", "inherit_environment"} {
		if !strings.Contains(notes, f) {
			t.Errorf("notes %q do not mention %s", notes, f)
		}
	}
	if got := strings.Split(str(t, ad, AttrIriNotes), "; "); !reflect.DeepEqual(got, sub.Notes) {
		t.Errorf("IriNotes = %q, want %q", got, sub.Notes)
	}
}

func TestExecutables(t *testing.T) {
	wrapper := "module load x\n\"$@\"\nrc=$?\necho done\nexit $rc\n"
	cases := []struct {
		name     string
		spec     api.JobSpec
		cmd      string
		run      []string // what the execute node runs, after any decoding
		transfer bool
		input    string
	}{
		{"absolute", api.JobSpec{Executable: ptr("/usr/bin/python3"), Arguments: &[]string{"x.py"}}, "/usr/bin/python3", []string{"/usr/bin/python3", "x.py"}, false, ""},
		{"relative path", api.JobSpec{Executable: ptr("bin/run.sh")}, "/home/alice/w/bin/run.sh", []string{"/home/alice/w/bin/run.sh"}, true, ""},
		{"dot path", api.JobSpec{Executable: ptr("./run.sh"), Arguments: &[]string{""}}, "/home/alice/w/run.sh", []string{"/home/alice/w/run.sh", ""}, true, ""},
		{"command name", api.JobSpec{Executable: ptr("python3"), Arguments: &[]string{"-c", "print('hi')"}}, EnvExecutable, []string{"python3", "-c", "print('hi')"}, false, ""},
		{"wrapper", api.JobSpec{Executable: ptr("bash"), Arguments: &[]string{"-c", "echo $X"}, PreLaunch: ptr("module load x"), PostLaunch: ptr("echo done")},
			"/bin/sh", []string{"/bin/sh", "-c", wrapper, "htcondor-iri", "bash", "-c", "echo $X"}, false, ""},
		{"wrapper relative", api.JobSpec{Executable: ptr("bin/a.sh"), PostLaunch: ptr("true")},
			"/bin/sh", []string{"/bin/sh", "-c", "\"$@\"\nrc=$?\ntrue\nexit $rc\n", "htcondor-iri", "./a.sh"}, false, "/home/alice/w/bin/a.sh"},
		{"line breaks", api.JobSpec{Executable: ptr("/usr/bin/python3"), Arguments: &[]string{"-c", "a\nb\\c %s \\c\r\n\n", ""}},
			"/bin/sh", []string{"/usr/bin/python3", "-c", "a\nb\\c %s \\c\r\n\n", ""}, false, ""},
		{"line breaks relative", api.JobSpec{Executable: ptr("run.sh/../x.sh"), Arguments: &[]string{"x\ny"}},
			"/bin/sh", []string{"./x.sh", "x\ny"}, false, "/home/alice/w/x.sh"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.spec.Directory = ptr("/home/alice/w")
			sub, err := Translate(c.spec, baseOpts())
			if err != nil {
				t.Fatal(err)
			}
			ad := adFor(t, sub)
			if got := str(t, ad, "Cmd"); got != c.cmd {
				t.Errorf("Cmd = %q, want %q", got, c.cmd)
			}
			if got := runArgv(t, ad); !reflect.DeepEqual(got, c.run) {
				t.Errorf("runs %q, want %q", got, c.run)
			}
			// HTCondor writes TransferExecutable only when it is false.
			b, ok := ad.EvaluateAttrBool("TransferExecutable")
			if !ok {
				b = true
			}
			if b != c.transfer {
				t.Errorf("TransferExecutable = %v, want %v", b, c.transfer)
			}
			in, _ := ad.EvaluateAttrString("TransferInput")
			if in != c.input {
				t.Errorf("TransferInput = %q, want %q", in, c.input)
			}
		})
	}
}

// runArgv is the argument vector the execute node runs for ad: through
// env for a command name, and decoded by a real /bin/sh when the
// arguments were encoded.
func runArgv(t *testing.T, ad *classad.ClassAd) []string {
	t.Helper()
	cmd := str(t, ad, "Cmd")
	var args []string
	if raw, ok := ad.EvaluateAttrString("Arguments"); ok {
		args = splitV2(raw)
	}
	switch {
	case cmd == EnvExecutable:
		return args
	case cmd == "/bin/sh" && len(args) >= 3 && args[0] == "-c" && args[1] == decodeAndRun:
		// The decoder with its final exec replaced by printing the
		// decoded arguments, NUL-terminated.
		script, ok := strings.CutSuffix(decodeAndRun, `exec "$@"`)
		if !ok {
			t.Fatalf("decodeAndRun does not end by running its arguments: %s", decodeAndRun)
		}
		out, err := exec.Command("/bin/sh", append([]string{"-c", script + `printf '%s\0' "$@"`, args[2]}, args[3:]...)...).Output()
		if err != nil {
			t.Fatalf("decoding: %v", err)
		}
		dec := strings.Split(string(out), "\x00")
		return dec[:len(dec)-1]
	}
	return append([]string{cmd}, args...)
}

func TestPathsRoundTrip(t *testing.T) {
	for _, p := range []string{`/tmp/a b/c`, `/tmp/q"uote`, `/tmp/hash#x`, `/tmp/it's`, `/tmp/é/ü`, `/tmp/x=y`} {
		spec := api.JobSpec{Executable: ptr("/bin/true"), Directory: ptr("/tmp"), StdoutPath: ptr(p)}
		sub, err := Translate(spec, baseOpts())
		if err != nil {
			t.Errorf("%q: %v", p, err)
			continue
		}
		if got := str(t, adFor(t, sub), "Out"); got != p {
			t.Errorf("Out = %q, want %q", got, p)
		}
	}
}

func TestResourceMapping(t *testing.T) {
	cases := []struct {
		r               api.ResourceSpec
		cpus, mem, gpus int64
		hasCPU, hasGPU  bool
	}{
		{api.ResourceSpec{Memory: ptr(1)}, 0, 1, 0, false, false},
		{api.ResourceSpec{Memory: ptr(1 << 20)}, 0, 1, 0, false, false},
		{api.ResourceSpec{Memory: ptr(1<<20 + 1)}, 0, 2, 0, false, false},
		{api.ResourceSpec{ProcessesPerNode: ptr(4), CpuCoresPerProcess: ptr(2)}, 8, 0, 0, true, false},
		{api.ResourceSpec{ProcessCount: ptr(3)}, 3, 0, 0, true, false},
		{api.ResourceSpec{CpuCoresPerProcess: ptr(5)}, 5, 0, 0, true, false},
		{api.ResourceSpec{ProcessesPerNode: ptr(2), GpuCoresPerProcess: ptr(1)}, 2, 0, 2, true, true},
		{api.ResourceSpec{NodeCount: ptr(1), ProcessCount: ptr(2), ProcessesPerNode: ptr(2)}, 2, 0, 0, true, false},
	}
	for i, c := range cases {
		spec := api.JobSpec{Executable: ptr("/bin/true"), Directory: ptr("/tmp"), Resources: &c.r}
		sub, err := Translate(spec, baseOpts())
		if err != nil {
			t.Errorf("case %d: %v", i, err)
			continue
		}
		ad := adFor(t, sub)
		if c.hasCPU {
			if got := num(t, ad, "RequestCpus"); got != c.cpus {
				t.Errorf("case %d: RequestCpus = %d, want %d", i, got, c.cpus)
			}
		}
		if c.mem > 0 {
			if got := num(t, ad, "RequestMemory"); got != c.mem {
				t.Errorf("case %d: RequestMemory = %d, want %d", i, got, c.mem)
			}
		}
		if c.hasGPU {
			if got := num(t, ad, "RequestGpus"); got != c.gpus {
				t.Errorf("case %d: RequestGpus = %d, want %d", i, got, c.gpus)
			}
		}
	}
}

func TestEnvironment(t *testing.T) {
	plain := map[string]string{"OMP_NUM_THREADS": "4", "B": "x y", "C": "it's"}
	tricky := map[string]string{"A": `$HOME "q" \n`, "B": `ends\`, "T": "tab\there", "E": ""}
	for name, env := range map[string]map[string]string{"plain": plain, "tricky": tricky} {
		spec := api.JobSpec{Executable: ptr("/bin/env"), Directory: ptr("/tmp"), Environment: &env}
		sub, err := Translate(spec, baseOpts())
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, viaEdit := sub.Exact["Environment"]; viaEdit != (name == "tricky") {
			t.Errorf("%s: Environment through Exact = %v", name, viaEdit)
		}
		got := map[string]string{}
		for _, kv := range splitV2(str(t, adFor(t, sub), "Environment")) {
			k, v, _ := strings.Cut(kv, "=")
			got[k] = v
		}
		if !reflect.DeepEqual(got, env) {
			t.Errorf("%s: environment = %q, want %q", name, got, env)
		}
	}
}

func TestContainer(t *testing.T) {
	spec := api.JobSpec{Executable: ptr("/usr/bin/python3"), Directory: ptr("/tmp"), Container: &api.Container{Image: "docker://python:3.12"}}
	sub, err := Translate(spec, baseOpts())
	if err != nil {
		t.Fatal(err)
	}
	ad := adFor(t, sub)
	// The container universe is the vanilla universe wanting a container.
	if want, _ := ad.EvaluateAttrBool("WantContainer"); !want || num(t, ad, "JobUniverse") != 5 {
		t.Errorf("WantContainer = %v, JobUniverse = %d", want, num(t, ad, "JobUniverse"))
	}
	if got := str(t, ad, "ContainerImage"); got != "docker://python:3.12" {
		t.Errorf("ContainerImage = %q", got)
	}
}

func TestAccountsAndCustomAttributes(t *testing.T) {
	o := baseOpts()
	o.AccountAttribute = "AccountingGroup"
	spec := api.JobSpec{Executable: ptr("/bin/true"), Directory: ptr("/tmp"), Attributes: &api.JobAttributes{
		Account:          ptr("grp_x"),
		CustomAttributes: &map[string]string{"constraint": `gpu && "a\b"`},
	}}
	sub, err := Translate(spec, o)
	if err != nil {
		t.Fatal(err)
	}
	ad := adFor(t, sub)
	if got := str(t, ad, "AccountingGroup"); got != "Grp_X.alice" {
		t.Errorf("AccountingGroup = %q, want Grp_X.alice", got)
	}
	if got := str(t, ad, "IriConstraint"); got != `gpu && "a\b"` {
		t.Errorf("IriConstraint = %q", got)
	}

	// The job carries the project's own spelling.
	o.AccountAttribute = "ProjectName"
	if sub, err = Translate(spec, o); err != nil {
		t.Fatal(err)
	} else if got := str(t, adFor(t, sub), "ProjectName"); got != "Grp_X" {
		t.Errorf("ProjectName = %q, want Grp_X", got)
	}

	// An account that is not one of the user's projects is refused, and
	// with no projects every account is.
	spec.Attributes.Account = ptr("someone-elses")
	_, err = Translate(spec, o)
	wantRefusal(t, err, http.StatusUnprocessableEntity, "attributes.account")
	o.Accounts = nil
	spec.Attributes.Account = ptr("grp_x")
	_, err = Translate(spec, o)
	wantRefusal(t, err, http.StatusUnprocessableEntity, "attributes.account")
}

func TestDefaultDirectory(t *testing.T) {
	o := baseOpts()
	spec := api.JobSpec{Executable: ptr("/bin/true"), StdoutPath: ptr("out.txt")}
	_, err := Translate(spec, o)
	wantRefusal(t, err, http.StatusUnprocessableEntity, "directory")

	o.HomeDir = func(u string) (string, error) { return "/home/" + u, nil }
	sub, err := Translate(spec, o)
	if err != nil {
		t.Fatal(err)
	}
	ad := adFor(t, sub)
	if str(t, ad, "Iwd") != "/home/alice" || str(t, ad, "Out") != "/home/alice/out.txt" {
		t.Errorf("Iwd/Out = %s %s", str(t, ad, "Iwd"), str(t, ad, "Out"))
	}

	o.HomeDir = func(u string) (string, error) { return "/var/empty", nil }
	_, err = Translate(spec, o)
	wantRefusal(t, err, http.StatusUnprocessableEntity, "directory")
}

func wantRefusal(t *testing.T, err error, status int, field string) {
	t.Helper()
	var e *iri.Error
	if !errors.As(err, &e) {
		t.Fatalf("err = %v, want an *iri.Error %d naming %s", err, status, field)
	}
	if e.Status != status {
		t.Errorf("status = %d, want %d (%v)", e.Status, status, e)
	}
	if len(e.InvalidParams) != 1 || e.InvalidParams[0].Name != field {
		t.Errorf("invalid params = %+v, want %s", e.InvalidParams, field)
	}
	if !strings.HasPrefix(e.Detail, field+": ") {
		t.Errorf("detail %q does not name %s", e.Detail, field)
	}
}

func TestRefusals(t *testing.T) {
	base := func() api.JobSpec {
		return api.JobSpec{Executable: ptr("/bin/true"), Directory: ptr("/tmp")}
	}
	cases := []struct {
		name   string
		edit   func(*api.JobSpec, *Options)
		status int
		field  string
	}{
		{"launcher", func(s *api.JobSpec, _ *Options) { s.Launcher = ptr("srun") }, 501, "launcher"},
		{"backslash path", func(s *api.JobSpec, _ *Options) { s.StdoutPath = ptr(`/tmp/back\slash`) }, 422, "stdout_path"},
		{"env line break", func(s *api.JobSpec, _ *Options) { s.Environment = &map[string]string{"M": "a\nb"} }, 422, "environment.M"},
		{"name line break", func(s *api.JobSpec, _ *Options) { s.Name = ptr("a\r") }, 422, "name"},
		{"node_count 2", func(s *api.JobSpec, _ *Options) { s.Resources = &api.ResourceSpec{NodeCount: ptr(2)} }, 501, "resources.node_count"},
		{"node_count 0", func(s *api.JobSpec, _ *Options) { s.Resources = &api.ResourceSpec{NodeCount: ptr(0)} }, 422, "resources.node_count"},
		{"exclusive reject", func(s *api.JobSpec, o *Options) {
			o.Exclusive = ExclusiveReject
			s.Resources = &api.ResourceSpec{ExclusiveNodeUse: ptr(true)}
		}, 501, "resources.exclusive_node_use"},
		{"memory 0", func(s *api.JobSpec, _ *Options) { s.Resources = &api.ResourceSpec{Memory: ptr(0)} }, 422, "resources.memory"},
		{"processes disagree", func(s *api.JobSpec, _ *Options) {
			s.Resources = &api.ResourceSpec{ProcessCount: ptr(4), ProcessesPerNode: ptr(2)}
		}, 422, "resources.process_count"},
		{"cpu 0", func(s *api.JobSpec, _ *Options) { s.Resources = &api.ResourceSpec{CpuCoresPerProcess: ptr(0)} }, 422, "resources.cpu_cores_per_process"},
		{"unknown resource field", func(s *api.JobSpec, _ *Options) {
			s.Resources = &api.ResourceSpec{AdditionalProperties: map[string]any{"walltime": 5}}
		}, 422, "resources.walltime"},
		{"volume mounts", func(s *api.JobSpec, _ *Options) {
			s.Container = &api.Container{Image: "x", VolumeMounts: &[]api.VolumeMount{{Source: "/a", Target: "/b"}}}
		}, 501, "container.volume_mounts"},
		{"empty image", func(s *api.JobSpec, _ *Options) { s.Container = &api.Container{Image: " "} }, 422, "container.image"},
		{"reservation", func(s *api.JobSpec, _ *Options) { s.Attributes = &api.JobAttributes{ReservationId: ptr("r1")} }, 501, "attributes.reservation_id"},
		{"queue", func(s *api.JobSpec, _ *Options) { s.Attributes = &api.JobAttributes{QueueName: ptr("gpu")} }, 422, "attributes.queue_name"},
		{"duration", func(s *api.JobSpec, _ *Options) { s.Attributes = &api.JobAttributes{Duration: ptr(0)} }, 422, "attributes.duration"},
		{"account chars", func(s *api.JobSpec, _ *Options) { s.Attributes = &api.JobAttributes{Account: ptr(`a"b`)} }, 422, "attributes.account"},
		{"custom attribute", func(s *api.JobSpec, _ *Options) {
			s.Attributes = &api.JobAttributes{CustomAttributes: &map[string]string{"nope": "1"}}
		}, 422, "attributes.custom_attributes.nope"},
		{"unknown attribute field", func(s *api.JobSpec, _ *Options) {
			s.Attributes = &api.JobAttributes{AdditionalProperties: map[string]any{"directory": "/tmp"}}
		}, 422, "attributes.directory"},
		{"no executable", func(s *api.JobSpec, _ *Options) { s.Executable = nil }, 422, "executable"},
		{"bad command name", func(s *api.JobSpec, _ *Options) { s.Executable = ptr("a b") }, 422, "executable"},
		{"dollar executable", func(s *api.JobSpec, _ *Options) { s.Executable = ptr("/bin/$(x)") }, 422, "executable"},
		{"relative directory", func(s *api.JobSpec, _ *Options) { s.Directory = ptr("work") }, 422, "directory"},
		{"directory outside roots", func(s *api.JobSpec, _ *Options) { s.Directory = ptr("/etc") }, 422, "directory"},
		{"dot-dot escape", func(s *api.JobSpec, _ *Options) { s.StdoutPath = ptr("../etc/passwd") }, 422, "stdout_path"},
		{"dollar path", func(s *api.JobSpec, _ *Options) { s.StderrPath = ptr("/tmp/$(Cluster).err") }, 422, "stderr_path"},
		{"newline path", func(s *api.JobSpec, _ *Options) { s.StdinPath = ptr("/tmp/a\nqueue") }, 422, "stdin_path"},
		{"space path", func(s *api.JobSpec, _ *Options) { s.StdoutPath = ptr("/tmp/a ") }, 422, "stdout_path"},
		{"env name", func(s *api.JobSpec, _ *Options) { s.Environment = &map[string]string{"A-B": "1"} }, 422, "environment.A-B"},
		{"nul argument", func(s *api.JobSpec, _ *Options) { s.Arguments = &[]string{"a\x00b"} }, 422, "arguments[0]"},
		{"no roots", func(_ *api.JobSpec, o *Options) { o.Roots = nil }, 422, "directory"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, o := base(), baseOpts()
			c.edit(&s, &o)
			sub, err := Translate(s, o)
			if err == nil {
				t.Fatalf("accepted:\n%s", sub.File)
			}
			wantRefusal(t, err, c.status, c.field)
		})
	}
}

func TestRequestHash(t *testing.T) {
	a, b := toolkitSpec(), toolkitSpec()
	if RequestHash("r", a) != RequestHash("r", b) {
		t.Error("equal specs hash differently")
	}
	if RequestHash("r", a) == RequestHash("s", a) {
		t.Error("the resource is not part of the hash")
	}
	b.Arguments = &[]string{"Hello", "AmSC"}
	if RequestHash("r", a) == RequestHash("r", b) {
		t.Error("different arguments hash alike")
	}
	// A body with explicit nulls decodes to the same spec as one without.
	var x, y api.JobSpec
	if err := json.Unmarshal([]byte(`{"executable":"/bin/true","name":null,"resources":null}`), &x); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(`{"executable":"/bin/true"}`), &y); err != nil {
		t.Fatal(err)
	}
	if RequestHash("r", x) != RequestHash("r", y) {
		t.Error("null and absent fields hash differently")
	}
}

func TestLiteralRoundTrip(t *testing.T) {
	cases := []string{"", "plain", `a"b`, `back\slash\`, `a\"b`, `ends\"`, `"`, `\`, `\\"\"`, "tab\tand\x01ctl",
		"$(Cluster) $$(Memory) $ENV(HOME)", "é ü 中", "'single'"}
	n := 0
	for _, s := range cases {
		lit, ok := Literal(s)
		if !ok {
			t.Errorf("Literal(%q) refused", s)
			continue
		}
		if got, ok := ParseOldString(lit); !ok || got != s {
			t.Errorf("Literal(%q) = %s reads back as %q %v", s, lit, got, ok)
		}
		n++
	}
	if n != len(cases) {
		t.Errorf("checked %d of %d", n, len(cases))
	}
	for _, s := range []string{"a\nb", "a\rb"} {
		if _, ok := Literal(s); ok {
			t.Errorf("Literal(%q) accepted a line break", s)
		}
	}
}

// ParseOldString follows the schedd's old-syntax lexer, including where
// it differs from the new syntax.
func TestParseOldString(t *testing.T) {
	for lit, want := range map[string]string{
		`"plain"`: "plain",
		`"a\b"`:   `a\b`,  // a backslash is an ordinary character
		`"a\\b"`:  `a\\b`, // so two stay two
		`"a\nb"`:  `a\nb`, // and \n is not a newline
		`"a\"b"`:  `a"b`,  // except before a quote
		`"a\\"b"`: `a\"b`, // the last backslash is dropped
		`"ab\"`:   `ab\`,  // a backslash-quote that ends the value ends it
		`"a\""`:   `a"`,   // a quote at the end
		`""`:      "",
	} {
		if got, ok := ParseOldString(lit); !ok || got != want {
			t.Errorf("ParseOldString(%s) = %q %v, want %q", lit, got, ok, want)
		}
	}
	for _, bad := range []string{``, `"`, `"abc`, `abc"`, `"a"b"`} {
		if got, ok := ParseOldString(bad); ok {
			t.Errorf("ParseOldString(%s) = %q, want a refusal", bad, got)
		}
	}
}

// FuzzLiteral: every string without a line break survives Literal and
// the schedd's reading of it.
func FuzzLiteral(f *testing.F) {
	for _, s := range []string{"", `a"b`, `\`, `\"`, `x\`, "é"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		lit, ok := Literal(s)
		if ok == HasLineBreak(s) {
			t.Fatalf("Literal(%q) ok=%v", s, ok)
		}
		if !ok {
			return
		}
		if got, ok := ParseOldString(lit); !ok || got != s {
			t.Fatalf("Literal(%q) = %s reads back as %q %v", s, lit, got, ok)
		}
	})
}

func TestSubmitSafe(t *testing.T) {
	for s, want := range map[string]bool{"abc 'x' #y": true, "": true, "a$b": false, `a\b`: true, `C:\`: true, `a\"b`: false, `a"b`: false, "a\nb": false, "a\x7f": false} {
		if SubmitSafe(s) != want {
			t.Errorf("SubmitSafe(%q) = %v", s, !want)
		}
	}
}

// FuzzTranslate: whatever JSON a client sends that decodes into a JobSpec,
// Translate never panics, and either refuses with a typed error naming a
// field or produces a submit file golang-htcondor accepts whose job runs
// exactly the requested command.
func FuzzTranslate(f *testing.F) {
	seeds := []string{
		`{"executable":"/bin/echo","arguments":["Hello AmSC"],"directory":"/tmp","stdout_path":"o.log"}`,
		`{"executable":"bash","arguments":["-lc","echo \"$(date)\"\nexit 3"],"directory":"/home/alice","resources":{"node_count":1,"exclusive_node_use":true}}`,
		`{"executable":"x/y","pre_launch":"set -e","post_launch":"echo $?","directory":"/tmp","environment":{"A":"$B","C":"'\""}}`,
		`{"executable":"/bin/true","directory":"/tmp","resources":{"memory":1,"process_count":2,"cpu_cores_per_process":3,"gpu_cores_per_process":1}}`,
		`{"executable":"/bin/true","directory":"/tmp","attributes":{"duration":5,"queue_name":"debug","account":"p1","custom_attributes":{"constraint":"\\$x"}}}`,
		`{"executable":"/bin/true","directory":"/tmp","container":{"image":"docker://alpine"},"name":"n\n$(x)"}`,
		`{"executable":"python3","arguments":["", "''", " ", "\t", "\\", "a''b"],"directory":"/tmp/x/../y"}`,
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, body string) {
		var spec api.JobSpec
		if json.Unmarshal([]byte(body), &spec) != nil {
			return
		}
		sub, err := Translate(spec, baseOpts())
		if err != nil {
			var e *iri.Error
			if !errors.As(err, &e) || (e.Status != 422 && e.Status != 501) || len(e.InvalidParams) != 1 {
				t.Fatalf("refusal is not a typed 422/501 naming a field: %#v", err)
			}
			return
		}
		ad := adFor(t, sub)
		if got := str(t, ad, "Cmd"); got != sub.Request.Executable {
			t.Fatalf("Cmd = %q, want %q", got, sub.Request.Executable)
		}
		raw, _ := ad.EvaluateAttrString("Arguments")
		got := splitV2(raw)
		if len(got) != len(sub.Request.Arguments) || (len(got) > 0 && !reflect.DeepEqual(got, sub.Request.Arguments)) {
			t.Fatalf("arguments = %q, want %q", got, sub.Request.Arguments)
		}
		// What the execute node runs is the program and exactly the
		// requested arguments.
		if deref(spec.PreLaunch) == "" && deref(spec.PostLaunch) == "" {
			var want []string
			if spec.Arguments != nil {
				want = *spec.Arguments
			}
			run := runArgv(t, ad)
			if len(run) != len(want)+1 || (len(want) > 0 && !reflect.DeepEqual(run[1:], want)) {
				t.Fatalf("runs %q, want the program and %q", run, want)
			}
		}
		if spec.Environment != nil && len(*spec.Environment) > 0 {
			got := map[string]string{}
			for _, kv := range splitV2(str(t, ad, "Environment")) {
				k, v, _ := strings.Cut(kv, "=")
				got[k] = v
			}
			if !reflect.DeepEqual(got, *spec.Environment) {
				t.Fatalf("environment = %q, want %q", got, *spec.Environment)
			}
		}
		if sub.Request.Stdout != "" && str(t, ad, "Out") != sub.Request.Stdout {
			t.Fatalf("Out = %q, want %q", str(t, ad, "Out"), sub.Request.Stdout)
		}
		if spec.Name != nil && *spec.Name != "" && str(t, ad, "JobBatchName") != *spec.Name {
			t.Fatalf("JobBatchName = %q, want %q", str(t, ad, "JobBatchName"), *spec.Name)
		}
	})
}
