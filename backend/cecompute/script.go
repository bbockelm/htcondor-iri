package cecompute

import (
	"strings"
)

// script is what the job's generated shell script does, in order: change
// to the directory, open stdin, export the environment, run pre_launch,
// run the executable (under the launcher), run post_launch, and exit with
// the executable's status.
type script struct {
	dir, stdin string
	envNames   []string
	env        map[string]string
	pre, post  string
	launcher   []string
	exe        string
	args       []string
}

// buildScript renders s as a bash script for `bash -s`.
//
// bash reads a script from stdin one command at a time, and the script
// replaces stdin, so all of it is one function defined first and called
// on the last line, which bash has read before anything runs.
func buildScript(s script) string {
	var b strings.Builder
	b.WriteString("# htcondor-iri job script\n")
	b.WriteString("iri_main() {\n")
	b.WriteString("\tcd -- " + shq(s.dir) + " || { echo \"htcondor-iri: cannot enter the job directory\" >&2; return 1; }\n")
	b.WriteString("\texec 0<" + shq(s.stdin) + " || { echo \"htcondor-iri: cannot open stdin\" >&2; return 1; }\n")
	for _, n := range s.envNames {
		b.WriteString("\texport " + n + "=" + shq(s.env[n]) + "\n")
	}
	if s.pre != "" {
		b.WriteString("\teval " + shq(s.pre) + " || { iri_rc=$?; echo \"htcondor-iri: pre_launch failed with status $iri_rc\" >&2; return $iri_rc; }\n")
	}
	b.WriteString("\t")
	for _, w := range s.launcher {
		b.WriteString(shq(w) + " ")
	}
	b.WriteString(shq(s.exe))
	for _, a := range s.args {
		b.WriteString(" " + shq(a))
	}
	b.WriteString("\n\tiri_rc=$?\n")
	if s.post != "" {
		b.WriteString("\teval " + shq(s.post) + "\n")
	}
	b.WriteString("\treturn $iri_rc\n")
	b.WriteString("}\n")
	b.WriteString("unset " + ScriptEnv + "; iri_main; exit $?\n")
	return b.String()
}

// shq quotes s for the shell: inside single quotes nothing is special, and
// a single quote is written '\''.
func shq(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
