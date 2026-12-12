package selftest

import (
	"context"
	"strings"

	"github.com/bbockelm/htcondor-iri/internal/config"
)

func checkFilesystems(ctx context.Context, r *Report, e *Env) {
	const g = "filesystem"
	cfg := e.Config
	colocated := cfg.Topology == config.TopologyColocated
	if len(cfg.Filesystems) == 0 {
		r.Warn(g, "resources", "add a filesystem resource (IRI_FILESYSTEMS) covering the directories jobs write to",
			"no filesystem resource: the filesystem and task groups answer 501, and clients cannot fetch job output")
	}
	for _, fs := range cfg.Filesystems {
		if !colocated {
			r.Skip(g, fs.Name, "%s is on the schedd's host; `self-test -e2e` uses it there", fs.Root)
			continue
		}
		fi, err := e.Stat(fs.Root)
		switch {
		case err != nil:
			r.Fail(g, fs.Name, "create the directory or fix IRI_FILESYSTEM_"+fs.Name+"_ROOT", "root %s: %v", fs.Root, err)
			continue
		case !fi.IsDir():
			r.Fail(g, fs.Name, "IRI_FILESYSTEM_"+fs.Name+"_ROOT must name a directory", "root %s is not a directory", fs.Root)
			continue
		}
		var warned bool
		prefix := "IRI_FILESYSTEM_" + fs.Name + "_ROOT:"
		for _, w := range cfg.Warnings {
			if strings.HasPrefix(w, prefix) {
				warned = true
				r.Warn(g, fs.Name, "choose a root with no /proc or other mount point beneath it, or accept that tasks can reach into those mounts",
					"%s", strings.TrimSpace(strings.TrimPrefix(w, prefix)))
			}
		}
		if !warned {
			r.Pass(g, fs.Name, "root %s exists; os.Root confines it (no /proc or mount point beneath it)", fs.Root)
		}
	}
	checkTaskExecutable(ctx, r, e)
}

// checkTaskExecutable checks that IRI_TASK_EXECUTABLE is this program on
// the schedd's host.
func checkTaskExecutable(ctx context.Context, r *Report, e *Env) {
	const g = "filesystem"
	cfg := e.Config
	exe := cfg.Tasks.Executable
	if len(cfg.Filesystems) == 0 {
		return
	}
	if cfg.Topology != config.TopologyColocated {
		r.Skip(g, "task-executable", "%s is on the schedd's host; `self-test -e2e` runs a task there", exe)
		return
	}
	fi, err := e.Stat(exe)
	switch {
	case err != nil:
		r.Fail(g, "task-executable", "install htcondor-iri there, or set IRI_TASK_EXECUTABLE to where it is", "IRI_TASK_EXECUTABLE %s: %v", exe, err)
		return
	case fi.IsDir() || fi.Mode()&0o111 == 0:
		r.Fail(g, "task-executable", "IRI_TASK_EXECUTABLE must name the htcondor-iri program", "%s is not an executable file", exe)
		return
	}
	tctx, cancel := e.timeout(ctx)
	defer cancel()
	out, err := e.Run(tctx, exe, "version")
	got := strings.TrimSpace(string(out))
	switch want := "htcondor-iri " + e.Version; {
	case err != nil:
		r.Fail(g, "task-executable", "IRI_TASK_EXECUTABLE must name the htcondor-iri program", "`%s version` fails: %v: %s", exe, err, oneLine(out))
	case e.Version != "" && got != want:
		r.Warn(g, "task-executable", "install the same htcondor-iri as the server runs", "%s reports %q; this program is %q", exe, got, want)
	default:
		r.Pass(g, "task-executable", "%s is %s", exe, got)
	}
}
