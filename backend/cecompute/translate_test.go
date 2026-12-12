package cecompute

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bbockelm/htcondor-iri/api"
	"github.com/bbockelm/htcondor-iri/iri"
)

func specOf(t testing.TB, js string) api.JobSpec {
	t.Helper()
	var s api.JobSpec
	if err := json.Unmarshal([]byte(js), &s); err != nil {
		t.Fatalf("spec %s: %v", js, err)
	}
	return s
}

func opts() TranslateOptions {
	return TranslateOptions{ResourceID: "rid", Queue: "debug", Roots: []string{"/home", "/scratch"}, HomeDir: "/home/alice"}
}

// TestTranslateAttributes is the CE column of the JobSpec table: each
// field's job attributes.
func TestTranslateAttributes(t *testing.T) {
	cases := []struct {
		name string
		spec string
		o    func(*TranslateOptions)
		want map[string]any // attributes that must have these values
		none []string       // attributes that must be absent
		note string         // a note that must be recorded
	}{
		{name: "defaults", spec: `{"executable":"/bin/true"}`,
			want: map[string]any{"xcount": int64(1), "queue": "debug", "WantWholeNode": true, "Iwd": "/home/alice",
				"Out": "/dev/null", "Err": "/dev/null", "In": "/dev/null", "Cmd": "/bin/bash", "TransferExecutable": false,
				"IriJob": true, "IriResource": "rid", "Arguments": "'-c' 'printenv IRI_JOB_SCRIPT | base64 -d | /bin/bash -s'"},
			none: []string{"HostNumber", "maxMemory", "BatchRuntime", "BatchProject", "RequestGPUs", "JobBatchName"},
			note: "directory: not given"},
		{name: "paths relative to directory", spec: `{"executable":"x","directory":"/home/alice/w","stdout_path":"o.txt","stderr_path":"/scratch/e.txt"}`,
			want: map[string]any{"Iwd": "/home/alice/w", "Out": "/home/alice/w/o.txt", "Err": "/scratch/e.txt"}},
		{name: "memory rounds up to MiB", spec: `{"executable":"x","resources":{"memory":1048577}}`,
			want: map[string]any{"maxMemory": int64(2)}},
		{name: "duration in whole minutes", spec: `{"executable":"x","attributes":{"duration":90}}`,
			want: map[string]any{"BatchRuntime": int64(120)}, note: "rounded up to 2 minutes"},
		{name: "duration exact", spec: `{"executable":"x","attributes":{"duration":300}}`,
			want: map[string]any{"BatchRuntime": int64(300)}},
		{name: "queue_name equal to the resource's", spec: `{"executable":"x","attributes":{"queue_name":"debug"}}`,
			want: map[string]any{"queue": "debug"}},
		{name: "account", spec: `{"executable":"x","attributes":{"account":"alice-proj"}}`,
			want: map[string]any{"BatchProject": "alice-proj"}},
		{name: "name", spec: `{"executable":"x","name":"my job"}`, want: map[string]any{"JobBatchName": "my job"}},
		{name: "exclusive false", spec: `{"executable":"x","resources":{"exclusive_node_use":false}}`, none: []string{"WantWholeNode"}},
		{name: "exclusive ignored by policy", spec: `{"executable":"x"}`, o: func(o *TranslateOptions) { o.Exclusive = ExclusiveIgnore },
			none: []string{"WantWholeNode"}, note: "exclusive_node_use: ignored"},
		{name: "cores: process_count x cores per process", spec: `{"executable":"x","resources":{"process_count":4,"cpu_cores_per_process":2}}`,
			want: map[string]any{"xcount": int64(8)}, none: []string{"HostNumber"}},
		{name: "xcount is the total over nodes", spec: `{"executable":"x","resources":{"node_count":2,"processes_per_node":3}}`,
			want: map[string]any{"xcount": int64(6), "HostNumber": int64(2), "SMPGranularity": int64(3)}},
		{name: "cores per node count every process's cores", spec: `{"executable":"x","resources":{"node_count":2,"process_count":4,"cpu_cores_per_process":3}}`,
			want: map[string]any{"xcount": int64(12), "SMPGranularity": int64(6)}},
		{name: "nodes from processes", spec: `{"executable":"x","resources":{"process_count":5,"processes_per_node":2}}`,
			want: map[string]any{"xcount": int64(5), "HostNumber": int64(3)}, none: []string{"SMPGranularity"}},
		{name: "node_count alone: one process per node", spec: `{"executable":"x","resources":{"node_count":3}}`,
			want: map[string]any{"xcount": int64(3), "HostNumber": int64(3)}},
		{name: "node_count 1 is passed", spec: `{"executable":"x","resources":{"node_count":1}}`,
			want: map[string]any{"HostNumber": int64(1)}, none: []string{"SMPGranularity"}},
		{name: "gpus per node", spec: `{"executable":"x","resources":{"node_count":2,"process_count":4,"gpu_cores_per_process":1}}`,
			want: map[string]any{"RequestGPUs": int64(2)}},
		{name: "custom attribute allowed", spec: `{"executable":"x","attributes":{"custom_attributes":{"constraint":"gpu"}}}`,
			o: func(o *TranslateOptions) {
				o.CustomAttributes = map[string]string{"constraint": "BatchExtraSubmitArgs"}
			},
			want: map[string]any{"BatchExtraSubmitArgs": "gpu"}},
		{name: "inherit_environment noted", spec: `{"executable":"x","inherit_environment":true}`, note: "inherit_environment"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			o := opts()
			if tc.o != nil {
				tc.o(&o)
			}
			tr, err := Translate(specOf(t, tc.spec), o)
			if err != nil {
				t.Fatal(err)
			}
			for k, v := range tc.want {
				if tr.Attrs[k] != v {
					t.Errorf("%s = %#v, want %#v", k, tr.Attrs[k], v)
				}
			}
			for _, k := range tc.none {
				if v, ok := tr.Attrs[k]; ok {
					t.Errorf("%s = %#v, want it unset", k, v)
				}
			}
			if tc.note != "" && !strings.Contains(strings.Join(tr.Notes, "|"), tc.note) {
				t.Errorf("notes %q lack %q", tr.Notes, tc.note)
			}
			if strings.Contains(strings.Join(tr.Notes, ""), "; ") {
				t.Errorf("a note contains the IriNotes separator: %q", tr.Notes)
			}
			if tr.Attrs[AttrIriRequestHash] != RequestHash("rid", specOf(t, tc.spec)) {
				t.Error("request hash not recorded")
			}
			back, err := DecodeSpec(tr.Attrs[AttrIriJobSpec].(string))
			if err != nil || back.Executable == nil || *back.Executable != "x" && *back.Executable != "/bin/true" {
				t.Errorf("IriJobSpec does not round-trip: %v %v", back, err)
			}
		})
	}
}

// TestTranslateRefusals: each refusal names the field and has the right
// status.
func TestTranslateRefusals(t *testing.T) {
	cases := []struct {
		name, spec string
		o          func(*TranslateOptions)
		status     int
		field      string
	}{
		{"no executable", `{}`, nil, 422, "executable"},
		{"container", `{"executable":"x","container":{"image":"alpine"}}`, nil, 501, "container"},
		{"reservation", `{"executable":"x","attributes":{"reservation_id":"r1"}}`, nil, 501, "attributes.reservation_id"},
		{"other queue", `{"executable":"x","attributes":{"queue_name":"short"}}`, nil, 422, "attributes.queue_name"},
		{"relative directory", `{"executable":"x","directory":"work"}`, nil, 422, "directory"},
		{"directory outside roots", `{"executable":"x","directory":"/tmp"}`, nil, 422, "directory"},
		{"dot-dot out of a root", `{"executable":"x","directory":"/home/../etc"}`, nil, 422, "directory"},
		{"directory with a space", `{"executable":"x","directory":"/home/alice/my dir"}`, nil, 422, "directory"},
		{"directory with a glob", `{"executable":"x","directory":"/home/alice/a*"}`, nil, 422, "directory"},
		{"stdout with a quote", `{"executable":"x","stdout_path":"/home/alice/a\"b"}`, nil, 422, "stdout_path"},
		{"stdout with a dollar", `{"executable":"x","stdout_path":"$HOME/o"}`, nil, 422, "stdout_path"},
		{"stderr outside roots", `{"executable":"x","stderr_path":"/etc/passwd"}`, nil, 422, "stderr_path"},
		{"stdin escaping by dot-dot", `{"executable":"x","stdin_path":"../../etc/shadow"}`, nil, 422, "stdin_path"},
		{"no home and no directory", `{"executable":"x"}`, func(o *TranslateOptions) { o.HomeDir = "" }, 422, "directory"},
		{"no roots", `{"executable":"x"}`, func(o *TranslateOptions) { o.Roots = nil }, 422, "directory"},
		{"bad env name", `{"executable":"x","environment":{"A-B":"1"}}`, nil, 422, "environment"},
		{"reserved env name", `{"executable":"x","environment":{"IRI_JOB_SCRIPT":"1"}}`, nil, 422, "environment"},
		{"NUL in argument", `{"executable":"x","arguments":["a\u0000b"]}`, nil, 422, "arguments[0]"},
		{"newline in executable", `{"executable":"a\nb"}`, nil, 422, "executable"},
		{"zero nodes", `{"executable":"x","resources":{"node_count":0}}`, nil, 422, "resources.node_count"},
		{"negative memory", `{"executable":"x","resources":{"memory":-1}}`, nil, 422, "resources.memory"},
		{"zero duration", `{"executable":"x","attributes":{"duration":0}}`, nil, 422, "attributes.duration"},
		{"processes do not fit", `{"executable":"x","resources":{"node_count":2,"processes_per_node":2,"process_count":5}}`, nil, 422, "resources.process_count"},
		{"fewer processes than nodes", `{"executable":"x","resources":{"node_count":3,"process_count":2}}`, nil, 422, "resources.process_count"},
		{"negative gpus", `{"executable":"x","resources":{"gpu_cores_per_process":-1}}`, nil, 422, "resources.gpu_cores_per_process"},
		{"absurd cores", `{"executable":"x","resources":{"process_count":2000000,"cpu_cores_per_process":2000}}`, nil, 422, "resources.cpu_cores_per_process"},
		{"multi-node off", `{"executable":"x","resources":{"node_count":2}}`, func(o *TranslateOptions) { o.MultiNode = MultiNodeNo }, 501, "resources.node_count"},
		{"exclusive rejected", `{"executable":"x"}`, func(o *TranslateOptions) { o.Exclusive = ExclusiveReject }, 501, "resources.exclusive_node_use"},
		{"bad account", `{"executable":"x","attributes":{"account":"a b"}}`, nil, 422, "attributes.account"},
		{"custom attribute not allowed", `{"executable":"x","attributes":{"custom_attributes":{"k":"v"}}}`, nil, 422, "attributes.custom_attributes"},
		{"unknown launcher", `{"executable":"x","launcher":"jsrun"}`, nil, 501, "launcher"},
		{"malformed launcher", `{"executable":"x","launcher":"srun; rm"}`, nil, 422, "launcher"},
		{"control character in name", `{"executable":"x","name":"a\tb"}`, nil, 422, "name"},
		{"too large", `{"executable":"x","arguments":["` + strings.Repeat("a", MaxScriptBytes) + `"]}`, nil, 422, "arguments"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			o := opts()
			if tc.o != nil {
				tc.o(&o)
			}
			_, err := Translate(specOf(t, tc.spec), o)
			var ie *iri.Error
			if !errors.As(err, &ie) {
				t.Fatalf("err = %v, want an *iri.Error", err)
			}
			if ie.Status != tc.status {
				t.Errorf("status = %d, want %d (%s)", ie.Status, tc.status, ie.Detail)
			}
			if len(ie.InvalidParams) != 1 || ie.InvalidParams[0].Name != tc.field {
				t.Errorf("field = %+v, want %s (%s)", ie.InvalidParams, tc.field, ie.Detail)
			}
		})
	}
}

// blahpSafe is what passes through BLAHP's argument handling (wordexp,
// then word splitting in the generated batch script) unchanged.
func blahpSafe(s string) bool {
	return !strings.ContainsAny(s, "$`\\\"'()&;\n*?[]{}~#")
}

// TestLaunchCommandSurvivesBLAHP: what the batch job runs is made only of
// characters BLAHP passes through unchanged, and the script travels as
// base64.
func TestLaunchCommandSurvivesBLAHP(t *testing.T) {
	for _, a := range launchArgs {
		// '|' and spaces are fine inside the double quotes BLAHP writes.
		if !blahpSafe(a) {
			t.Errorf("launch argument %q has a character BLAHP rewrites", a)
		}
	}
	tr, err := Translate(specOf(t, `{"executable":"/bin/echo","arguments":["$HOME","a'b","(x)&y"],"environment":{"V":"\"q\" $z"}}`), opts())
	if err != nil {
		t.Fatal(err)
	}
	env := tr.Attrs["Environment"].(string)
	name, val, _ := strings.Cut(env, "=")
	if name != ScriptEnv || strings.ContainsAny(val, " '\"$\\") {
		t.Errorf("Environment = %q, want %s=<base64>", env, ScriptEnv)
	}
}

// TestScriptRuns runs a translated job the way the batch node does: the
// launch command, with the script in its environment, from a directory
// that is not the job's (BLAHP starts in a scratch directory).
func TestScriptRuns(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	root := t.TempDir()
	dir := filepath.Join(root, "work")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "in.txt"), []byte("from-stdin\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	spec := specOf(t, `{"executable":"bash","arguments":["-c","printf \"[%s]\" \"$@\"; echo; pwd; echo \"V=$V P=$P\"; cat; echo rel > rel.txt; exit 7","argv0","a b","c'd","$HOME","e(f)&g","h\"i"],
		"environment":{"V":"x $y \"z\""},"stdin_path":"in.txt",
		"pre_launch":"export P=pre; echo pre-ran >&2","post_launch":"echo post-ran >&2; false"}`)
	spec.Directory = &dir
	o := opts()
	o.Roots = []string{root}
	tr, err := Translate(spec, o)
	if err != nil {
		t.Fatal(err)
	}
	if tr.Attrs["In"] != "/dev/null" {
		t.Errorf("In = %v: the script opens stdin itself", tr.Attrs["In"])
	}
	var stdout, stderr strings.Builder
	cmd := exec.Command(launchCmd, launchArgs...)
	cmd.Dir = t.TempDir()
	_, enc, _ := strings.Cut(tr.Attrs["Environment"].(string), "=")
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), ScriptEnv + "=" + enc}
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err = cmd.Run()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 7 {
		t.Fatalf("exit: %v (want status 7, the executable's, not post_launch's); stderr: %s", err, stderr.String())
	}
	realDir, _ := filepath.EvalSymlinks(dir)
	want := "[a b][c'd][$HOME][e(f)&g][h\"i]\n" + realDir + "\nV=x $y \"z\" P=pre\nfrom-stdin\n"
	if got := strings.Replace(stdout.String(), dir+"\n", realDir+"\n", 1); got != want {
		t.Errorf("stdout:\n%q\nwant:\n%q", got, want)
	}
	if stderr.String() != "pre-ran\npost-ran\n" {
		t.Errorf("stderr = %q", stderr.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "rel.txt")); err != nil {
		t.Errorf("a relative output did not land in the job's directory: %v", err)
	}
}

func TestScriptPreLaunchFailureStops(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	dir := t.TempDir()
	o := opts()
	o.Roots = []string{dir}
	spec := specOf(t, `{"executable":"touch","arguments":["ran"],"pre_launch":"false"}`)
	spec.Directory = &dir
	tr, err := Translate(spec, o)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(launchCmd, launchArgs...)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), ScriptEnv + "=" + base64.StdEncoding.EncodeToString([]byte(tr.Script))}
	if err := cmd.Run(); err == nil {
		t.Error("a failed pre_launch did not fail the job")
	}
	if _, err := os.Stat(filepath.Join(dir, "ran")); err == nil {
		t.Error("the executable ran after pre_launch failed")
	}
}

func TestLauncherPrefix(t *testing.T) {
	tr, err := Translate(specOf(t, `{"executable":"hostname","launcher":"srun","resources":{"node_count":2,"processes_per_node":2,"cpu_cores_per_process":3}}`), opts())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(tr.Script, "\t'srun' '--ntasks=4' '--cpus-per-task=3' 'hostname'\n") {
		t.Errorf("script:\n%s", tr.Script)
	}
	tr, err = Translate(specOf(t, `{"executable":"a.out","launcher":"mpirun","resources":{"process_count":8}}`), opts())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(tr.Script, "\t'mpirun' '-n' '8' 'a.out'\n") {
		t.Errorf("script:\n%s", tr.Script)
	}
}

// FuzzTranslate: translation never panics, and either refuses with an
// *iri.Error or produces a job whose script decodes and whose attributes
// have the types the ad builder takes.
func FuzzTranslate(f *testing.F) {
	for _, s := range []string{
		`{"executable":"/bin/true"}`,
		`{"executable":"bash","arguments":["-lc","echo hi"],"directory":"/home/u","stdout_path":"o","resources":{"node_count":2,"processes_per_node":2,"memory":1000},"attributes":{"duration":60,"queue_name":"debug","account":"p"}}`,
		`{"executable":"x","launcher":"srun","pre_launch":"module load x","post_launch":"echo done","environment":{"A":"b"}}`,
		`{"executable":"x","resources":{"process_count":3,"processes_per_node":2,"gpu_cores_per_process":1}}`,
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, js string) {
		var spec api.JobSpec
		if json.Unmarshal([]byte(js), &spec) != nil {
			return
		}
		tr, err := Translate(spec, opts())
		if err != nil {
			var ie *iri.Error
			if !errors.As(err, &ie) {
				t.Fatalf("untyped refusal: %v", err)
			}
			return
		}
		if _, err := buildAd(baseSubmit, tr); err != nil {
			t.Fatalf("buildAd: %v", err)
		}
		_, enc, _ := strings.Cut(tr.Attrs["Environment"].(string), "=")
		if _, err := base64.StdEncoding.DecodeString(enc); err != nil {
			t.Fatal(err)
		}
	})
}
