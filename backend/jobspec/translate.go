// Package jobspec turns an IRI JobSpec into an HTCondor submission and an
// HTCondor job ad back into an IRI job status. It holds no connections:
// backends feed it a spec or an ad and act on what it returns.
package jobspec

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/bbockelm/htcondor-iri/api"
	"github.com/bbockelm/htcondor-iri/iri"
)

// Job attributes htcondor-iri sets on every job it submits.
const (
	AttrIriJob         = "IriJob"         // true
	AttrIriTestJob     = "IriTestJob"     // true on a test job from the web interface
	AttrIriJobSpec     = "IriJobSpec"     // the JobSpec as JSON, base64
	AttrIriRequestHash = "IriRequestHash" // RequestHash of the submit
	AttrIriResource    = "IriResource"    // the compute resource id
	AttrIriNotes       = "IriNotes"       // fields accepted but ignored, "; "-separated
	// AttrIriPending is true while a job is held after submit for the
	// attributes the submit file could not carry (Submission.Exact).
	AttrIriPending = "IriPending"
	// AttrIriLastUpdateKey and AttrIriLastUpdateHash record the last
	// keyed update, so that its replay is answered without re-applying.
	AttrIriLastUpdateKey  = "IriLastUpdateKey"
	AttrIriLastUpdateHash = "IriLastUpdateHash"
)

// Exclusive-node policies (IRI_AP_EXCLUSIVE).
const (
	ExclusiveIgnore = "ignore"
	ExclusiveReject = "reject"
)

// EnvExecutable runs a bare command name (an executable with no slash)
// through PATH on the execute node, as PSI/J executors do.
const EnvExecutable = "/usr/bin/env"

// Options is the deployment policy a translation applies.
type Options struct {
	// ResourceID is the compute resource the job is submitted to; it is
	// part of the request hash and recorded on the job.
	ResourceID string
	// User is the local account the job is submitted as.
	User string
	// Roots are the filesystem roots (absolute, cleaned). Every path a
	// job reads or writes on the access point must lie under one.
	Roots []string
	// HomeDir returns a user's home directory, the job's directory when
	// the spec names none. nil: a spec must name its directory.
	HomeDir func(user string) (string, error)
	// QueueNames are the accepted attributes.queue_name values; "*"
	// accepts any. Empty accepts only an absent queue_name.
	QueueNames []string
	// AccountAttribute is the job attribute attributes.account is stored
	// in (ProjectName, or AccountingGroup for a group of the user).
	AccountAttribute string
	// Accounts are the projects the user may charge. attributes.account
	// must be one of them, compared without regard to case as HTCondor's
	// userMap() and ClassAd string comparison do, and the job carries the
	// spelling given here. With none, any account is refused.
	Accounts []string
	// Exclusive is ExclusiveIgnore (the default) or ExclusiveReject.
	Exclusive string
	// CustomAttributes maps allowed custom_attributes keys to job
	// attributes.
	CustomAttributes map[string]string
	// TestJob marks the job a test job (AttrIriTestJob): set for the web
	// interface's test jobs (iri.IsTestJob), never from the JobSpec.
	TestJob bool
}

// Submission is a translated JobSpec.
type Submission struct {
	// File is the submit file.
	File string
	// Exact holds string attributes whose values the submit language
	// cannot carry (see SubmitSafe), by attribute name. When it is not
	// empty, File submits the job on hold with IriPending = true; the
	// caller sets these attributes (as Literal values) and IriPending =
	// false, then releases the job.
	Exact map[string]string
	// Notes name the fields that were accepted but have no effect.
	Notes []string
	// Hash is RequestHash(ResourceID, spec).
	Hash string
	// Request is what the job will run, for tests and logs.
	Request Request
	// Account is the project the job is charged to ("" for none), in
	// the spelling of the caller's project list; Duration its wall-time
	// limit in seconds (attributes.duration, 0 for none); Cpus the cores
	// it requests (0 when the spec names none: one).
	Account  string
	Duration int64
	Cpus     int64
}

// Request is the resolved command of a submission.
type Request struct {
	Executable         string
	Arguments          []string
	TransferExecutable bool
	Directory          string
	Stdin, Stdout      string
	Stderr             string
	TransferInput      []string
}

// RequestHash is the SHA-256 of a submit or update request: the resource
// and the canonical JSON of the spec. Two bodies that decode to the same
// spec hash alike.
func RequestHash(resourceID string, spec api.JobSpec) string {
	b, err := json.Marshal(spec)
	if err != nil {
		// api.JobSpec holds only JSON-native values; Marshal cannot fail.
		panic(fmt.Sprintf("jobspec: marshal JobSpec: %v", err))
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

const lineBreak = "contains a line break, which a job attribute cannot carry"

var accountRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._@+-]{0,127}$`)

// Translate turns spec into an AP-mode submission, or refuses it with an
// *iri.Error naming the field: NotImplemented for what the deployment
// cannot do at all, Unprocessable for a wrong value.
func Translate(spec api.JobSpec, o Options) (*Submission, error) {
	t := &translator{o: o, exact: map[string]string{}}
	if err := t.run(spec); err != nil {
		return nil, err
	}
	sub := &Submission{Exact: t.exact, Notes: t.notes, Hash: RequestHash(o.ResourceID, spec), Request: t.req,
		Account: t.account, Duration: t.duration, Cpus: t.cpus}
	t.attr(AttrIriJob, "true")
	if o.TestJob {
		t.attr(AttrIriTestJob, "true")
	}
	t.strAttr(AttrIriResource, o.ResourceID)
	t.strAttr(AttrIriJobSpec, EncodeSpec(spec))
	t.strAttr(AttrIriRequestHash, sub.Hash)
	if len(t.notes) > 0 {
		t.strAttr(AttrIriNotes, strings.Join(t.notes, "; "))
	}
	for _, k := range slices.Sorted(maps.Keys(t.exact)) {
		if HasLineBreak(t.exact[k]) {
			return nil, iri.Unprocessable(k, lineBreak)
		}
	}
	if len(t.exact) > 0 {
		t.line("hold", "true")
		t.attr(AttrIriPending, "true")
	} else {
		sub.Exact = nil
	}
	t.b.WriteString("queue\n")
	sub.File = t.b.String()
	return sub, nil
}

type translator struct {
	o     Options
	b     strings.Builder
	exact map[string]string
	notes []string
	req   Request
	// What allocation policy needs: see Submission.
	account  string
	duration int64
	cpus     int64
}

func (t *translator) line(cmd, value string) {
	t.b.WriteString(cmd + " = " + value + "\n")
}

// attr writes a ClassAd expression attribute; value is server-made.
func (t *translator) attr(name, expr string) {
	t.b.WriteString("MY." + name + " = " + expr + "\n")
}

// strAttr sets a string attribute, in the submit file when the language
// can carry the value and in Exact otherwise.
func (t *translator) strAttr(name, value string) {
	if SubmitSafe(value) {
		t.attr(name, `"`+value+`"`)
		return
	}
	t.exact[name] = value
}

func (t *translator) note(field, reason string) {
	t.notes = append(t.notes, field+": "+reason)
}

func (t *translator) run(spec api.JobSpec) error {
	if spec.Launcher != nil && *spec.Launcher != "" {
		return iri.NotImplemented("launcher", "jobs run as one process on one node here; there is no launcher to choose")
	}

	// Resources first: a multi-node request is refused whatever else the
	// spec says.
	res, err := t.resources(spec.Resources)
	t.cpus = res.cpus
	if err != nil {
		return err
	}
	if err := t.attributes(spec.Attributes); err != nil {
		return err
	}

	dir, err := t.directory(spec.Directory)
	if err != nil {
		return err
	}
	t.req.Directory = dir

	universe := "vanilla"
	if c := spec.Container; c != nil {
		if c.VolumeMounts != nil && len(*c.VolumeMounts) > 0 {
			return iri.NotImplemented("container.volume_mounts", "volume mounts are not supported; stage files with the job's directory instead")
		}
		if strings.TrimSpace(c.Image) == "" {
			return iri.Unprocessable("container.image", "must name an image")
		}
		if why := PathSafe(c.Image); why != "" {
			return iri.Unprocessable("container.image", why)
		}
		if c.Attributes != nil && len(*c.Attributes) > 0 {
			t.note("container.attributes", "ignored")
		}
		universe = "container"
	}
	t.line("universe", universe)
	if spec.Container != nil {
		t.line("container_image", spec.Container.Image)
	}

	if err := t.command(spec, dir); err != nil {
		return err
	}

	for _, s := range []struct {
		field string
		v     *string
		cmd   string
		dst   *string
	}{
		{"stdin_path", spec.StdinPath, "input", &t.req.Stdin},
		{"stdout_path", spec.StdoutPath, "output", &t.req.Stdout},
		{"stderr_path", spec.StderrPath, "error", &t.req.Stderr},
	} {
		if s.v == nil || *s.v == "" {
			continue
		}
		p, err := t.path(s.field, *s.v, dir)
		if err != nil {
			return err
		}
		*s.dst = p
		t.line(s.cmd, p)
	}

	if spec.Environment != nil && len(*spec.Environment) > 0 {
		names := make([]string, 0, len(*spec.Environment))
		for n := range *spec.Environment {
			if !ValidEnvName(n) {
				return iri.Unprocessable("environment."+n, "is not a valid environment variable name")
			}
			if HasLineBreak((*spec.Environment)[n]) {
				return iri.Unprocessable("environment."+n, lineBreak)
			}
			names = append(names, n)
		}
		slices.Sort(names)
		t.strAttr("Environment", EnvV2(names, *spec.Environment))
	}
	if spec.InheritEnvironment != nil && *spec.InheritEnvironment {
		t.note("inherit_environment", "ignored, a job gets the execute node's default environment plus its environment field")
	}
	if spec.Name != nil && *spec.Name != "" {
		if HasLineBreak(*spec.Name) {
			return iri.Unprocessable("name", lineBreak)
		}
		t.strAttr("JobBatchName", *spec.Name)
	}

	if res.cpus > 0 {
		t.line("request_cpus", strconv.FormatInt(res.cpus, 10))
	}
	if res.memoryMiB > 0 {
		t.line("request_memory", strconv.FormatInt(res.memoryMiB, 10))
	}
	if res.gpus > 0 {
		t.line("request_gpus", strconv.FormatInt(res.gpus, 10))
	}
	return nil
}

// command sets the executable, its arguments and the launch wrapper.
func (t *translator) command(spec api.JobSpec, dir string) error {
	if spec.Executable == nil || *spec.Executable == "" {
		return iri.Unprocessable("executable", "is required")
	}
	exe := *spec.Executable
	var args []string
	if spec.Arguments != nil {
		args = *spec.Arguments
	}
	for i, a := range args {
		if strings.ContainsRune(a, 0) {
			return iri.Unprocessable(fmt.Sprintf("arguments[%d]", i), "contains a NUL character")
		}
	}

	// What to run: an absolute path on the execute node, a path relative
	// to the directory (on the access point, transferred), or a command
	// name looked up through PATH on the execute node.
	var run string // the program as the job (or the wrapper) names it
	transfer := false
	var input []string
	switch {
	case filepath.IsAbs(exe):
		if why := PathSafe(exe); why != "" {
			return iri.Unprocessable("executable", why)
		}
		run = filepath.Clean(exe)
	case strings.Contains(exe, "/"):
		p, err := t.path("executable", exe, dir)
		if err != nil {
			return err
		}
		run = p
		transfer = true
	default:
		if why := PathSafe(exe); why != "" || strings.ContainsAny(exe, " \t") {
			return iri.Unprocessable("executable", "is not a valid command name")
		}
		run = exe
	}

	// prog is the program as a shell or env names it: transferred, it is
	// in the job's scratch directory.
	prog := run
	if transfer {
		prog = "./" + filepath.Base(run)
	}
	pre, post := deref(spec.PreLaunch), deref(spec.PostLaunch)
	wrapped := false
	if pre != "" || post != "" {
		// One shell runs pre_launch, the program and post_launch, and
		// exits with the program's status. The program and its
		// arguments are the shell's positional parameters, so nothing
		// in them is shell-parsed.
		var script strings.Builder
		if pre != "" {
			script.WriteString(pre + "\n")
		}
		script.WriteString("\"$@\"\nrc=$?\n")
		if post != "" {
			script.WriteString(post + "\n")
		}
		script.WriteString("exit $rc\n")
		args = append([]string{"/bin/sh", "-c", script.String(), "htcondor-iri", prog}, args...)
		wrapped = true
	} else {
		args = append([]string{prog}, args...)
	}
	// No job attribute can carry a line break, so an argument vector
	// holding one is passed encoded, as printf %b escapes, and a shell
	// decodes it and runs it.
	if slices.ContainsFunc(args, HasLineBreak) {
		enc := make([]string, len(args))
		for i, a := range args {
			enc[i] = printfEscape(a)
		}
		args = append([]string{"/bin/sh", "-c", decodeAndRun, "htcondor-iri"}, enc...)
		wrapped = true
	}
	switch {
	case wrapped:
		// A shell runs the program: a transferred program is an input.
		if transfer {
			if strings.Contains(run, ",") {
				return iri.Unprocessable("executable", "contains ',', which cannot be named in a transfer list")
			}
			input = append(input, run)
		}
		run, args, transfer = args[0], args[1:], false
	case filepath.IsAbs(run):
		args = args[1:]
	default:
		run = EnvExecutable
	}

	t.line("executable", run)
	t.line("transfer_executable", strconv.FormatBool(transfer))
	t.line("should_transfer_files", "YES")
	t.line("when_to_transfer_output", "ON_EXIT")
	if len(input) > 0 {
		t.line("transfer_input_files", strings.Join(input, ","))
	}
	if len(args) > 0 {
		t.strAttr("Arguments", ArgsV2(args))
	}
	t.req.Executable, t.req.Arguments, t.req.TransferExecutable, t.req.TransferInput = run, args, transfer, input
	return nil
}

// directory resolves the job's directory.
func (t *translator) directory(d *string) (string, error) {
	dir := deref(d)
	if dir == "" {
		if t.o.HomeDir == nil {
			return "", iri.Unprocessable("directory", "is required on this deployment")
		}
		home, err := t.o.HomeDir(t.o.User)
		if err != nil || home == "" {
			return "", iri.Unprocessable("directory", "is required: the account has no home directory to default to")
		}
		if why := PathSafe(home); why != "" || !filepath.IsAbs(home) {
			return "", iri.Unprocessable("directory", "is required: the account's home directory cannot be used as a default")
		}
		home = filepath.Clean(home)
		if !t.underRoot(home) {
			return "", iri.Unprocessable("directory", "is required: the account's home directory is not under a filesystem resource")
		}
		t.line("initialdir", home)
		return home, nil
	}
	if !filepath.IsAbs(dir) {
		return "", iri.Unprocessable("directory", "must be an absolute path")
	}
	p, err := t.path("directory", dir, "")
	if err != nil {
		return "", err
	}
	t.line("initialdir", p)
	return p, nil
}

// path resolves p against dir and checks it lies under a filesystem root.
func (t *translator) path(field, p, dir string) (string, error) {
	if why := PathSafe(p); why != "" {
		return "", iri.Unprocessable(field, why)
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(dir, p)
	}
	p = filepath.Clean(p)
	if !t.underRoot(p) {
		if len(t.o.Roots) == 0 {
			return "", iri.Unprocessable(field, "no filesystem resource is configured to hold "+p)
		}
		return "", iri.Unprocessable(field, p+" is not under a filesystem resource ("+strings.Join(t.o.Roots, ", ")+")")
	}
	return p, nil
}

func (t *translator) underRoot(p string) bool {
	for _, r := range t.o.Roots {
		if p == r || strings.HasPrefix(p, strings.TrimRight(r, "/")+"/") {
			return true
		}
	}
	return false
}

type resources struct {
	cpus, memoryMiB, gpus int64
}

func (t *translator) resources(r *api.ResourceSpec) (resources, error) {
	var out resources
	if r == nil {
		return out, nil
	}
	if k := firstKey(r.AdditionalProperties); k != "" {
		return out, iri.Unprocessable("resources."+k, "is not a ResourceSpec field")
	}
	positive := func(field string, v *int, min int) (int64, bool, error) {
		if v == nil {
			return 0, false, nil
		}
		if *v < min {
			return 0, false, iri.Unprocessable("resources."+field, fmt.Sprintf("must be at least %d", min))
		}
		return int64(*v), true, nil
	}
	nodes, hasNodes, err := positive("node_count", r.NodeCount, 1)
	if err != nil {
		return out, err
	}
	if hasNodes && nodes != 1 {
		return out, iri.NotImplemented("resources.node_count", "jobs here run on one node; node_count must be 1")
	}
	procs, hasProcs, err := positive("process_count", r.ProcessCount, 1)
	if err != nil {
		return out, err
	}
	ppn, hasPPN, err := positive("processes_per_node", r.ProcessesPerNode, 1)
	if err != nil {
		return out, err
	}
	cpp, hasCPP, err := positive("cpu_cores_per_process", r.CpuCoresPerProcess, 1)
	if err != nil {
		return out, err
	}
	gpp, hasGPP, err := positive("gpu_cores_per_process", r.GpuCoresPerProcess, 0)
	if err != nil {
		return out, err
	}
	if hasProcs && hasPPN && procs != ppn {
		return out, iri.Unprocessable("resources.process_count", "must equal processes_per_node on a single node")
	}
	perNode := int64(1)
	switch {
	case hasPPN:
		perNode = ppn
	case hasProcs:
		perNode = procs
	}
	if !hasCPP {
		cpp = 1
	}
	if hasPPN || hasProcs || hasCPP {
		out.cpus = perNode * cpp
	}
	if hasGPP {
		out.gpus = perNode * gpp
	}
	if r.Memory != nil {
		if *r.Memory <= 0 {
			return out, iri.Unprocessable("resources.memory", "must be a positive number of bytes")
		}
		const mib = 1 << 20
		out.memoryMiB = (int64(*r.Memory) + mib - 1) / mib
	}
	if r.ExclusiveNodeUse != nil && *r.ExclusiveNodeUse {
		if t.o.Exclusive == ExclusiveReject {
			return out, iri.NotImplemented("resources.exclusive_node_use", "jobs here share execute nodes; set it to false")
		}
		t.note("resources.exclusive_node_use", "ignored, jobs here share execute nodes")
	}
	if r.Attributes != nil && len(*r.Attributes) > 0 {
		t.note("resources.attributes", "ignored")
	}
	return out, nil
}

func (t *translator) attributes(a *api.JobAttributes) error {
	if a == nil {
		return nil
	}
	if k := firstKey(a.AdditionalProperties); k != "" {
		return iri.Unprocessable("attributes."+k, "is not a JobAttributes field")
	}
	if a.ReservationId != nil && *a.ReservationId != "" {
		return iri.NotImplemented("attributes.reservation_id", "reservations are not supported")
	}
	if a.Duration != nil {
		if *a.Duration <= 0 {
			return iri.Unprocessable("attributes.duration", "must be a positive number of seconds")
		}
		t.line("allowed_execute_duration", strconv.Itoa(*a.Duration))
		t.duration = int64(*a.Duration)
	}
	if q := deref(a.QueueName); q != "" {
		if !slices.Contains(t.o.QueueNames, q) && !slices.Contains(t.o.QueueNames, "*") {
			accepted := "none"
			if len(t.o.QueueNames) > 0 {
				accepted = strings.Join(t.o.QueueNames, ", ")
			}
			return iri.Unprocessable("attributes.queue_name", fmt.Sprintf("%q is not a queue here (accepted: %s)", q, accepted))
		}
	}
	if acct := deref(a.Account); acct != "" {
		if !accountRE.MatchString(acct) {
			return iri.Unprocessable("attributes.account", "is not a valid account name")
		}
		i := slices.IndexFunc(t.o.Accounts, func(a string) bool { return strings.EqualFold(a, acct) })
		if i < 0 {
			if len(t.o.Accounts) == 0 {
				return iri.Unprocessable("attributes.account", fmt.Sprintf("%q is not one of your projects; you have none to charge here", acct))
			}
			return iri.Unprocessable("attributes.account", fmt.Sprintf("%q is not one of your projects (%s)", acct, strings.Join(t.o.Accounts, ", ")))
		}
		acct = t.o.Accounts[i]
		if !accountRE.MatchString(acct) {
			return iri.Unprocessable("attributes.account", fmt.Sprintf("your project %q cannot be written as an account name", acct))
		}
		t.account = acct
		attr := t.o.AccountAttribute
		if attr == "" {
			attr = "ProjectName"
		}
		if strings.EqualFold(attr, "AccountingGroup") {
			t.line("accounting_group", acct)
			t.line("accounting_group_user", t.o.User)
		} else {
			t.attr(attr, `"`+acct+`"`)
		}
	}
	if a.CustomAttributes != nil {
		keys := make([]string, 0, len(*a.CustomAttributes))
		for k := range *a.CustomAttributes {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			attr, ok := t.o.CustomAttributes[k]
			if !ok {
				return iri.Unprocessable("attributes.custom_attributes."+k, "is not a custom attribute this deployment accepts")
			}
			if HasLineBreak((*a.CustomAttributes)[k]) {
				return iri.Unprocessable("attributes.custom_attributes."+k, lineBreak)
			}
			t.strAttr(attr, (*a.CustomAttributes)[k])
		}
	}
	if a.Attributes != nil && len(*a.Attributes) > 0 {
		t.note("attributes.attributes", "ignored")
	}
	return nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// firstKey is m's first key in sorted order, or "".
func firstKey(m map[string]any) string {
	if len(m) == 0 {
		return ""
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys[0]
}
