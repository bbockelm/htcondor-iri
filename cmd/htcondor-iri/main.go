// Command htcondor-iri serves the DOE IRI Facility API v2 in front of one
// HTCondor schedd.
package main

import (
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/bbockelm/htcondor-iri/backend/cecompute"
	"github.com/bbockelm/htcondor-iri/fsop"
)

// version is set at build time (-ldflags -X main.version=...).
var version = "dev"

// started is when the process started.
var started = time.Now()

// command is one subcommand. run receives the arguments after the
// subcommand's name and returns the exit status.
type command struct {
	summary string
	run     func(args []string, stdout, stderr io.Writer) int
}

// commands lists the subcommands.
var commands = map[string]command{
	"serve":      {"run the HTTP service", runServe},
	"config":     {"configuration tools (config check)", runConfig},
	"version":    {"print the version", runVersion},
	"fsop":       {"run one filesystem operation (used by task jobs)", runFsop},
	"ce-route":   {"check a job against an HTCondor-CE's routes (used by off-host route-check jobs)", runCERoute},
	"incident":   {"open, update, resolve or list incidents", runIncident},
	"event":      {"add or list events", runEvent},
	"mode":       {"show or set the service mode: normal, read-only, maintenance", runMode},
	"resource":   {"list resources; override or clear a resource's status; rename one", runResource},
	"allocation": {"allocations and usage: list, show, create, set, adjust, expire, delete, usage, reconcile-now", runAllocation},
	"issuer":     {"the off-host SciTokens issuer: init, list, rotate, jwks, schedd-config", runIssuer},
	"self-test":  {"check the deployment, optionally end to end (-e2e)", runSelfTest},
	"test-token": {"mint a token the running server accepts, for testing", runTestToken},
	"web":        {"the web interface: sessions revoke -user NAME", runWeb},
	"identity":   {"identity links: list, link, unlink", runIdentity},
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	args = daemonCoreArgs(args)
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

// daemonCoreArgs moves the DaemonCore options condor_master puts before
// the arguments from IRI_ARGS (htcondor-iri -local-name IRI serve) to after
// the subcommand, where serve reads them.
func daemonCoreArgs(args []string) []string {
	var dc []string
	i := 0
	for i < len(args) {
		switch args[i] {
		case "-local-name", "-sock":
			if i+1 >= len(args) {
				return args
			}
			dc = append(dc, args[i], args[i+1])
			i += 2
			continue
		case "-f", "-t":
			dc = append(dc, args[i])
			i++
			continue
		}
		break
	}
	if len(dc) == 0 || i >= len(args) {
		return args
	}
	out := append([]string{args[i]}, dc...)
	return append(out, args[i+1:]...)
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
		fmt.Fprintf(w, "  %-10s %s\n", n, commands[n].summary)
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

// runCERoute runs one off-host route check in the working directory of a
// route-check job (cecompute.RouteCommand).
func runCERoute(args []string, _, _ io.Writer) int {
	return cecompute.RouteCommand(args)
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
