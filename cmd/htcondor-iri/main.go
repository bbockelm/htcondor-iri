// Command htcondor-iri serves the DOE IRI Facility API v2 in front of one
// HTCondor schedd.
package main

import (
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/bbockelm/htcondor-iri/fsop"
)

// version is set at build time (-ldflags -X main.version=...).
var version = "dev"

// command is one subcommand. run receives the arguments after the
// subcommand's name and returns the exit status.
type command struct {
	summary string
	run     func(args []string, stdout, stderr io.Writer) int
}

// commands lists the subcommands. incident, event and issuer are
// placeholders until their packages exist.
var commands = map[string]command{
	"serve":    {"run the HTTP service", runServe},
	"config":   {"configuration tools (config check)", runConfig},
	"version":  {"print the version", runVersion},
	"fsop":     {"run one filesystem operation (used by task jobs)", runFsop},
	"incident": {"open, update, resolve or list incidents", notBuilt("incident")},
	"event":    {"add or list events", notBuilt("event")},
	"issuer":   {"list or rotate the SciTokens issuer keys (off-host)", notBuilt("issuer")},
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "-help" || args[0] == "--help" || args[0] == "help" {
		usage(stderr)
		if len(args) == 0 {
			return 2
		}
		return 0
	}
	cmd, ok := commands[args[0]]
	if !ok {
		fmt.Fprintf(stderr, "htcondor-iri: unknown command %q\n\n", args[0])
		usage(stderr)
		return 2
	}
	return cmd.run(args[1:], stdout, stderr)
}

func usage(w io.Writer) {
	fmt.Fprintln(w, "usage: htcondor-iri <command> [arguments]")
	fmt.Fprintln(w)
	names := make([]string, 0, len(commands))
	for n := range commands {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		fmt.Fprintf(w, "  %-9s %s\n", n, commands[n].summary)
	}
}

func runVersion(_ []string, stdout, _ io.Writer) int {
	fmt.Fprintf(stdout, "htcondor-iri %s\n", version)
	return 0
}

// runFsop runs one filesystem operation in the working directory of a
// task job (fsop.Command).
func runFsop(args []string, _, _ io.Writer) int {
	return fsop.Command(args)
}

func notBuilt(name string) func([]string, io.Writer, io.Writer) int {
	return func(_ []string, _, stderr io.Writer) int {
		fmt.Fprintf(stderr, "htcondor-iri %s: not built yet\n", name)
		return 2
	}
}

// joinNonEmpty joins the non-empty values with sep.
func joinNonEmpty(sep string, vals ...string) string {
	var out []string
	for _, v := range vals {
		if v != "" {
			out = append(out, v)
		}
	}
	return strings.Join(out, sep)
}
