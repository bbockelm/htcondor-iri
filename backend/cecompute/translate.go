// Package cecompute runs IRI jobs on an HTCondor-CE: each JobSpec becomes
// one vanilla-universe source job in the CE's schedd, submitted as the
// caller, which the CE's JobRouter hands to the site's batch system.
//
// The batch request travels in the source-job attributes the CE's router
// defaults read (xcount, maxMemory, BatchRuntime, queue, WantWholeNode,
// BatchProject, RequestGPUs, HostNumber, SMPGranularity). What the job runs travels as a
// base64 shell script in one environment variable: BLAHP re-parses a job's
// arguments and environment through wordexp and the shell, so anything but
// a few plain words arrives changed, and base64 arrives intact.
package cecompute

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/bbockelm/htcondor-iri/api"
	"github.com/bbockelm/htcondor-iri/iri"
)

// Job attributes htcondor-iri sets on every job it submits. The names and
// encodings are the AP backend's, so one reader serves both modes.
const (
	AttrIriJob         = "IriJob"         // true
	AttrIriJobSpec     = "IriJobSpec"     // the JobSpec as JSON, base64
	AttrIriRequestHash = "IriRequestHash" // RequestHash of the submit
	AttrIriResource    = "IriResource"    // the compute resource id
	AttrIriNotes       = "IriNotes"       // fields accepted but ignored, "; "-separated
)

// ScriptEnv is the environment variable carrying the job's script.
const ScriptEnv = "IRI_JOB_SCRIPT"

// launchArgs is what the source job runs: it decodes ScriptEnv and runs
// it with bash. Only words BLAHP passes through unchanged appear here (no
// $, quotes, backslashes, parentheses or &).
var launchArgs = []string{"-c", "printenv " + ScriptEnv + " | base64 -d | /bin/bash -s"}

// launchCmd is the source job's executable.
const launchCmd = "/bin/bash"

// MaxScriptBytes bounds the encoded script. It is one environment
// variable on the batch node, where a single string is limited to 128 KiB.
const MaxScriptBytes = 96 * 1024

// Exclusive-node policies (IRI_CE_EXCLUSIVE).
const (
	ExclusiveHonor  = "honor"  // exclusive_node_use true -> WantWholeNode
	ExclusiveIgnore = "ignore" // never ask for whole nodes; noted
	ExclusiveReject = "reject" // exclusive_node_use true -> 501
)

// Multi-node policies (IRI_CE_MULTINODE).
const (
	MultiNodeAuto = "auto" // check the routed ad of each multi-node job
	MultiNodeYes  = "yes"  // the CE's routes carry HostNumber
	MultiNodeNo   = "no"   // node_count > 1 -> 501
)

// TranslateOptions is the deployment policy a translation applies.
type TranslateOptions struct {
	// ResourceID is the compute resource the job is submitted to; it is
	// part of the request hash and recorded on the job.
	ResourceID string
	// Queue is the batch queue the resource submits to
	// (IRI_COMPUTE_<name>_QUEUE). A spec naming another queue is refused.
	Queue string
	// Roots are the filesystem roots (absolute, cleaned). The job's
	// directory and every file it names must lie under one.
	Roots []string
	// HomeDir is the user's home directory, the job's directory when the
	// spec names none. Empty: a spec must name its directory.
	HomeDir string
	// Exclusive is ExclusiveHonor (default), ExclusiveIgnore or
	// ExclusiveReject.
	Exclusive string
	// MultiNode is MultiNodeAuto (default), MultiNodeYes or MultiNodeNo.
	MultiNode string
	// CustomAttributes maps allowed custom_attributes keys to job
	// attributes. Any other key is refused.
	CustomAttributes map[string]string
}

// Translation is a JobSpec turned into a CE source job.
type Translation struct {
	// Attrs are the job attributes to set on top of the base job ad, by
	// name. Values are string, int64 or bool.
	Attrs map[string]any
	// Script is the shell script the job runs (before encoding).
	Script string
	// Nodes is the number of batch nodes requested.
	Nodes int
	// CoresPerNode is SMPGranularity: the cores on each node when the
	// processes divide evenly among more than one node, else 0.
	CoresPerNode int
	// Notes name the fields that were accepted but have no effect.
	Notes []string
	// Hash is RequestHash(ResourceID, spec).
	Hash string
}

// RequestHash is the SHA-256 of a submit or update request: the resource
// and the canonical JSON of the spec.
func RequestHash(resourceID string, spec api.JobSpec) string {
	b, err := json.Marshal(spec)
	if err != nil {
		// api.JobSpec holds only JSON-native values.
		panic(fmt.Sprintf("cecompute: marshal JobSpec: %v", err))
	}
	h := sha256.New()
	h.Write([]byte(resourceID))
	h.Write([]byte{0})
	h.Write(b)
	return hex.EncodeToString(h.Sum(nil))
}

// EncodeSpec is the value of IriJobSpec for spec.
func EncodeSpec(spec api.JobSpec) string {
	b, _ := json.Marshal(spec)
	return base64.StdEncoding.EncodeToString(b)
}

// DecodeSpec reads an IriJobSpec value.
func DecodeSpec(v string) (*api.JobSpec, error) {
	b, err := base64.StdEncoding.DecodeString(v)
	if err != nil {
		return nil, err
	}
	var spec api.JobSpec
	if err := json.Unmarshal(b, &spec); err != nil {
		return nil, err
	}
	return &spec, nil
}

var (
	envNameRE  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	accountRE  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._@+-]{0,127}$`)
	launcherRE = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.+-]*$`)
	jobNameRE  = regexp.MustCompile(`^[^\x00-\x1f\x7f]{1,256}$`)
)

// Translate turns spec into a CE source job under o. A refusal is an
// *iri.Error naming the field: NotImplemented for what the deployment
// cannot do, Unprocessable for a wrong value.
func Translate(spec api.JobSpec, o TranslateOptions) (*Translation, error) {
	t := &Translation{Attrs: map[string]any{}, Hash: RequestHash(o.ResourceID, spec)}
	note := func(format string, args ...any) { t.Notes = append(t.Notes, fmt.Sprintf(format, args...)) }

	if spec.Container != nil {
		return nil, iri.NotImplemented("container", "containers are not supported on this HTCondor-CE")
	}
	if spec.Launcher != nil && *spec.Launcher == "" {
		spec.Launcher = nil
	}

	// Paths.
	dir := ""
	if spec.Directory != nil && *spec.Directory != "" {
		dir = *spec.Directory
		if !filepath.IsAbs(dir) {
			return nil, iri.Unprocessable("directory", "must be an absolute path")
		}
	} else {
		if o.HomeDir == "" {
			return nil, iri.Unprocessable("directory", "is required (the user has no home directory to default to)")
		}
		dir = o.HomeDir
		note("directory: not given, so the job runs in %s", dir)
	}
	dir = filepath.Clean(dir)
	if why := unsafeDir(dir); why != "" {
		return nil, iri.Unprocessable("directory", why)
	}
	if err := underRoot("directory", dir, o.Roots); err != nil {
		return nil, err
	}
	resolve := func(field string, p *string, def string) (string, error) {
		if p == nil || *p == "" {
			return def, nil
		}
		v := *p
		if !filepath.IsAbs(v) {
			v = filepath.Join(dir, v)
		}
		v = filepath.Clean(v)
		if why := unsafeFile(v); why != "" {
			return "", iri.Unprocessable(field, why)
		}
		if err := underRoot(field, v, o.Roots); err != nil {
			return "", err
		}
		return v, nil
	}
	stdin, err := resolve("stdin_path", spec.StdinPath, "/dev/null")
	if err != nil {
		return nil, err
	}
	stdout, err := resolve("stdout_path", spec.StdoutPath, "/dev/null")
	if err != nil {
		return nil, err
	}
	stderr, err := resolve("stderr_path", spec.StderrPath, "/dev/null")
	if err != nil {
		return nil, err
	}

	// Command.
	if spec.Executable == nil || *spec.Executable == "" {
		return nil, iri.Unprocessable("executable", "is required")
	}
	exe := *spec.Executable
	if strings.ContainsAny(exe, "\x00\n") {
		return nil, iri.Unprocessable("executable", "contains a NUL or newline")
	}
	var args []string
	if spec.Arguments != nil {
		args = *spec.Arguments
	}
	for i, a := range args {
		if strings.ContainsRune(a, 0) {
			return nil, iri.Unprocessable(fmt.Sprintf("arguments[%d]", i), "contains a NUL character")
		}
	}
	var envNames []string
	env := map[string]string{}
	if spec.Environment != nil {
		for k, v := range *spec.Environment {
			if !envNameRE.MatchString(k) {
				return nil, iri.Unprocessable("environment", fmt.Sprintf("%q is not a valid environment variable name", k))
			}
			if k == ScriptEnv {
				return nil, iri.Unprocessable("environment", ScriptEnv+" is reserved by htcondor-iri")
			}
			if strings.ContainsRune(v, 0) {
				return nil, iri.Unprocessable("environment", fmt.Sprintf("the value of %s contains a NUL character", k))
			}
			envNames = append(envNames, k)
			env[k] = v
		}
		sort.Strings(envNames)
	}
	if spec.InheritEnvironment == nil || *spec.InheritEnvironment {
		note("inherit_environment: an API submission has no environment to inherit, so the job gets the batch node's default environment")
	}
	if spec.Name != nil && *spec.Name != "" {
		if !jobNameRE.MatchString(*spec.Name) {
			return nil, iri.Unprocessable("name", "must be 1 to 256 characters with no control characters")
		}
		t.Attrs["JobBatchName"] = *spec.Name
	}

	// Resources.
	r := api.ResourceSpec{}
	if spec.Resources != nil {
		r = *spec.Resources
	}
	shape, err := shapeOf(r)
	if err != nil {
		return nil, err
	}
	t.Nodes = shape.nodes
	if shape.nodes > 1 && o.MultiNode == MultiNodeNo {
		return nil, iri.NotImplemented("resources.node_count", "this HTCondor-CE's routes cannot request more than one batch node")
	}
	t.Attrs["xcount"] = int64(shape.cores)
	if shape.nodes > 1 || r.NodeCount != nil {
		t.Attrs["HostNumber"] = int64(shape.nodes)
	}
	// BLAHP's Slurm script asks for a node count with -N, which leaves
	// Slurm free to place the cores unevenly, or, given SMPGranularity,
	// with --ntasks-per-node, which places them exactly.
	if shape.nodes > 1 && shape.processes%shape.nodes == 0 {
		t.CoresPerNode = shape.cores / shape.nodes
		t.Attrs["SMPGranularity"] = int64(t.CoresPerNode)
	}
	if shape.gpusPerNode > 0 {
		t.Attrs["RequestGPUs"] = int64(shape.gpusPerNode)
	}
	if r.Memory != nil {
		if *r.Memory <= 0 {
			return nil, iri.Unprocessable("resources.memory", "must be a positive number of bytes")
		}
		t.Attrs["maxMemory"] = int64(math.Ceil(float64(*r.Memory) / (1 << 20)))
	}
	exclusive := r.ExclusiveNodeUse == nil || *r.ExclusiveNodeUse
	if exclusive {
		switch o.Exclusive {
		case ExclusiveIgnore:
			note("resources.exclusive_node_use: ignored, so the job may share its nodes")
		case ExclusiveReject:
			return nil, iri.NotImplemented("resources.exclusive_node_use", "exclusive node use is not offered here; set it to false")
		default:
			t.Attrs["WantWholeNode"] = true
		}
	}
	if r.Attributes != nil && len(*r.Attributes) > 0 {
		note("resources.attributes: ignored")
	}
	if len(r.AdditionalProperties) > 0 {
		note("resources: unknown fields ignored: %s", strings.Join(sortedKeys(r.AdditionalProperties), ", "))
	}

	// Attributes.
	t.Attrs["queue"] = o.Queue
	if a := spec.Attributes; a != nil {
		if a.Duration != nil {
			if *a.Duration <= 0 {
				return nil, iri.Unprocessable("attributes.duration", "must be a positive number of seconds")
			}
			// The batch system counts whole minutes.
			mins := (int64(*a.Duration) + 59) / 60
			t.Attrs["BatchRuntime"] = mins * 60
			if mins*60 != int64(*a.Duration) {
				note("attributes.duration: rounded up to %d minutes", mins)
			}
		}
		if a.QueueName != nil && *a.QueueName != "" && *a.QueueName != o.Queue {
			return nil, iri.Unprocessable("attributes.queue_name",
				fmt.Sprintf("this resource submits to queue %q; use the compute resource of queue %q instead", o.Queue, *a.QueueName))
		}
		if a.Account != nil && *a.Account != "" {
			if !accountRE.MatchString(*a.Account) {
				return nil, iri.Unprocessable("attributes.account", "is not a valid account name")
			}
			t.Attrs["BatchProject"] = *a.Account
		}
		if a.ReservationId != nil && *a.ReservationId != "" {
			return nil, iri.NotImplemented("attributes.reservation_id", "reservations are not supported on this HTCondor-CE")
		}
		if a.CustomAttributes != nil {
			for _, k := range sortedKeys(*a.CustomAttributes) {
				attr, ok := o.CustomAttributes[k]
				if !ok {
					return nil, iri.Unprocessable("attributes.custom_attributes", fmt.Sprintf("key %q is not allowed here", k))
				}
				t.Attrs[attr] = (*a.CustomAttributes)[k]
			}
		}
		if a.Attributes != nil && len(*a.Attributes) > 0 {
			note("attributes.attributes: ignored")
		}
		if len(a.AdditionalProperties) > 0 {
			note("attributes: unknown fields ignored: %s", strings.Join(sortedKeys(a.AdditionalProperties), ", "))
		}
	}

	// The script.
	launcher, err := launcherPrefix(spec.Launcher, shape)
	if err != nil {
		return nil, err
	}
	t.Script = buildScript(script{
		dir: dir, stdin: stdin, envNames: envNames, env: env,
		pre: deref(spec.PreLaunch), post: deref(spec.PostLaunch),
		launcher: launcher, exe: exe, args: args,
	})
	enc := base64.StdEncoding.EncodeToString([]byte(t.Script))
	if len(enc) > MaxScriptBytes {
		return nil, iri.Unprocessable("arguments", fmt.Sprintf("the job's command, environment and launch scripts encode to %d bytes; the limit is %d", len(enc), MaxScriptBytes))
	}

	t.Attrs["Iwd"] = dir
	t.Attrs["In"] = "/dev/null" // the script opens stdin itself
	t.Attrs["Out"] = stdout
	t.Attrs["Err"] = stderr
	t.Attrs["Cmd"] = launchCmd
	t.Attrs["TransferExecutable"] = false
	t.Attrs["Arguments"] = argsV2(launchArgs)
	t.Attrs["Environment"] = ScriptEnv + "=" + enc
	t.Attrs[AttrIriJob] = true
	t.Attrs[AttrIriJobSpec] = EncodeSpec(spec)
	t.Attrs[AttrIriRequestHash] = t.Hash
	t.Attrs[AttrIriResource] = o.ResourceID
	if len(t.Notes) > 0 {
		t.Attrs[AttrIriNotes] = strings.Join(t.Notes, "; ")
	}
	return t, nil
}

// shape is the batch request derived from a ResourceSpec.
type shape struct {
	nodes       int // batch nodes (HostNumber, -N)
	processes   int // total processes
	coresPerP   int // cores per process
	cores       int // total cores (xcount, -n)
	gpusPerNode int // RequestGPUs (--gres, per node)
}

// shapeOf works out nodes, processes and cores the way PSI/J does: the
// process count is process_count, or processes_per_node times the node
// count; the node count, when not given, is what the processes need.
func shapeOf(r api.ResourceSpec) (shape, error) {
	pos := func(field string, v *int) (int, bool, error) {
		if v == nil {
			return 0, false, nil
		}
		if *v < 1 {
			return 0, false, iri.Unprocessable("resources."+field, "must be at least 1")
		}
		return *v, true, nil
	}
	nodes, hasNodes, err := pos("node_count", r.NodeCount)
	if err != nil {
		return shape{}, err
	}
	pc, hasPC, err := pos("process_count", r.ProcessCount)
	if err != nil {
		return shape{}, err
	}
	ppn, hasPPN, err := pos("processes_per_node", r.ProcessesPerNode)
	if err != nil {
		return shape{}, err
	}
	cpp, hasCPP, err := pos("cpu_cores_per_process", r.CpuCoresPerProcess)
	if err != nil {
		return shape{}, err
	}
	gpp := 0
	if r.GpuCoresPerProcess != nil {
		if *r.GpuCoresPerProcess < 0 {
			return shape{}, iri.Unprocessable("resources.gpu_cores_per_process", "must not be negative")
		}
		gpp = *r.GpuCoresPerProcess
	}
	if !hasCPP {
		cpp = 1
	}
	if !hasNodes {
		nodes = 1
		if hasPC && hasPPN {
			nodes = (pc + ppn - 1) / ppn
		}
	}
	switch {
	case hasPC && hasPPN && pc > ppn*nodes:
		return shape{}, iri.Unprocessable("resources.process_count",
			fmt.Sprintf("%d processes do not fit on %d nodes at %d per node", pc, nodes, ppn))
	case !hasPC && hasPPN:
		pc = ppn * nodes
	case !hasPC:
		pc = nodes
	}
	if pc < nodes {
		return shape{}, iri.Unprocessable("resources.process_count",
			fmt.Sprintf("%d processes cannot occupy %d nodes", pc, nodes))
	}
	const maxCores = 1 << 20
	if int64(pc)*int64(cpp) > maxCores {
		return shape{}, iri.Unprocessable("resources.cpu_cores_per_process", "asks for more cores than any batch system has")
	}
	s := shape{nodes: nodes, processes: pc, coresPerP: cpp, cores: pc * cpp}
	if gpp > 0 {
		perNode := (pc + nodes - 1) / nodes
		if int64(perNode)*int64(gpp) > maxCores {
			return shape{}, iri.Unprocessable("resources.gpu_cores_per_process", "asks for more GPUs than any batch system has")
		}
		s.gpusPerNode = perNode * gpp
	}
	return s, nil
}

// launcherPrefix is the command the executable runs under, or nil to run
// it directly.
func launcherPrefix(l *string, s shape) ([]string, error) {
	name := ""
	if l != nil {
		name = *l
	}
	np := fmt.Sprint(s.processes)
	switch name {
	case "", "single":
		return nil, nil
	case "srun", "multiple":
		return []string{"srun", "--ntasks=" + np, "--cpus-per-task=" + fmt.Sprint(s.coresPerP)}, nil
	case "mpirun", "mpiexec":
		return []string{name, "-n", np}, nil
	}
	if !launcherRE.MatchString(name) {
		return nil, iri.Unprocessable("launcher", "must be single, multiple, srun, mpirun, mpiexec or a command name")
	}
	return nil, iri.NotImplemented("launcher", fmt.Sprintf("launcher %q is not supported here (single, multiple, srun, mpirun and mpiexec are)", name))
}

// unsafeDir reports why dir cannot be a source job's directory, or "".
// BLAHP's batch script changes into it unquoted, so white space and glob
// characters would split or expand it.
func unsafeDir(dir string) string {
	if why := unsafeFile(dir); why != "" {
		return why
	}
	if i := strings.IndexAny(dir, " \t*?[]{}'"); i >= 0 {
		return fmt.Sprintf("contains %q, which the batch system's job script cannot carry in a directory name", dir[i])
	}
	return ""
}

// unsafeFile reports why p cannot be a source job's stdout or stderr
// path, or "". BLAHP writes them inside double quotes in the batch script.
func unsafeFile(p string) string {
	for _, c := range p {
		if c < 0x20 || c == 0x7f {
			return "contains a control character"
		}
	}
	if i := strings.IndexAny(p, "\"$`\\"); i >= 0 {
		return fmt.Sprintf("contains %q, which the batch system's job script cannot carry in a path", p[i])
	}
	return ""
}

// underRoot refuses a path outside every configured filesystem root.
func underRoot(field, p string, roots []string) error {
	if p == "/dev/null" {
		return nil
	}
	for _, r := range roots {
		if p == r || strings.HasPrefix(p, strings.TrimSuffix(r, "/")+"/") {
			return nil
		}
	}
	if len(roots) == 0 {
		return iri.Unprocessable(field, "no filesystem is configured for jobs to use")
	}
	return iri.Unprocessable(field, fmt.Sprintf("%s is not under a filesystem root (%s)", p, strings.Join(roots, ", ")))
}

// argsV2 renders args as HTCondor's V2 argument string.
func argsV2(args []string) string {
	parts := make([]string, len(args))
	for i, a := range args {
		parts[i] = "'" + strings.ReplaceAll(a, "'", "''") + "'"
	}
	return strings.Join(parts, " ")
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
