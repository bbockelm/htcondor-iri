package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/bbockelm/htcondor-iri/internal/admin"
	"github.com/bbockelm/htcondor-iri/store"
)

const modeUsage = `usage: htcondor-iri mode show [-json] [-config FILE]
       htcondor-iri mode normal|read-only|maintenance [-message TEXT] [-until TIME] [-config FILE]

Show or set the service mode. In read-only and maintenance, every API
operation that changes state answers 503; reads are served. Maintenance
also opens an incident on every resource, resolved when the mode is set
back. -until (+duration or RFC 3339) ends the mode by itself at that time
(normal again, the maintenance incident resolved); clients are told it in
Retry-After.
Every server sharing htcondordb applies a change within seconds.
`

func runMode(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "-help" || args[0] == "--help" {
		fmt.Fprint(stderr, modeUsage)
		return 2
	}
	var err error
	switch args[0] {
	case "show":
		err = modeShow(args[1:], stdout, stderr)
	case store.ModeNormal, store.ModeReadOnly, store.ModeMaintenance:
		err = modeSet(args[0], args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "htcondor-iri mode: %q is not show, %s\n\n%s", args[0], strings.Join(store.Modes, ", "), modeUsage)
		return 2
	}
	return exitCode(stderr, "mode "+args[0], err)
}

// exitCode prints err for a subcommand and returns its exit status.
func exitCode(stderr io.Writer, what string, err error) int {
	switch {
	case err == nil:
		return 0
	case errors.Is(err, flag.ErrHelp) || errors.Is(err, errUsage):
		return 2
	}
	fmt.Fprintf(stderr, "htcondor-iri %s: %v\n", what, err)
	return 1
}

func modeSet(mode string, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("mode "+mode, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, modeUsage); fs.PrintDefaults() }
	file := fs.String("config", "", "root HTCondor configuration file (default: $CONDOR_CONFIG)")
	message := fs.String("message", "", "why, shown to users and in refusals (read-only and maintenance)")
	until := fs.String("until", "", "when the mode ends by itself: +duration or RFC 3339 (read-only and maintenance)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		fs.Usage()
		return errUsage
	}
	e, err := cliSetup(*file, stdout, stderr)
	if err != nil {
		return err
	}
	in := modeInput(mode, *message)
	if in.Until, err = e.optTime(*until); err != nil {
		return err
	}
	m, err := e.admin.SetMode(e.ctx, e.caller(), in)
	if err != nil {
		return cliError(err)
	}
	printMode(stdout, m, nil, e)
	return nil
}

func modeShow(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("mode show", flag.ContinueOnError)
	fs.SetOutput(stderr)
	file := fs.String("config", "", "root HTCondor configuration file (default: $CONDOR_CONFIG)")
	asJSON := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		fs.Usage()
		return errUsage
	}
	e, err := cliSetup(*file, stdout, stderr)
	if err != nil {
		return err
	}
	st, err := e.store.ServiceState(e.ctx)
	if err != nil {
		return err
	}
	// As it applies now: a mode past its until-time is normal.
	st = admin.Effective(st, time.Now())
	if *asJSON {
		return printJSON(stdout, struct {
			Mode      store.Mode       `json:"mode"`
			Overrides []store.Override `json:"resource_status_overrides"`
		}{st.Mode, append([]store.Override{}, st.Overrides...)})
	}
	printMode(stdout, st.Mode, st.Overrides, e)
	return nil
}

func printMode(w io.Writer, m store.Mode, overrides []store.Override, e *cliEnv) {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintf(tw, "mode:\t%s\n", m.Mode)
	if m.Message != "" {
		fmt.Fprintf(tw, "message:\t%s\n", m.Message)
	}
	if m.Until != nil {
		fmt.Fprintf(tw, "until:\t%s\n", m.Until.Format(time.RFC3339))
	}
	if !m.Since.IsZero() && m.Since.Unix() > 0 {
		fmt.Fprintf(tw, "since:\t%s (by %s)\n", m.Since.Format(time.RFC3339), m.SetBy)
	}
	if m.IncidentID != "" {
		fmt.Fprintf(tw, "incident:\t%s\n", m.IncidentID)
	}
	for _, o := range overrides {
		fmt.Fprintf(tw, "override:\t%s %s (%s)\n", e.resourceName(o.ResourceID), o.Status, o.Reason)
	}
	_ = tw.Flush()
}

const resourceUsage = `usage: htcondor-iri resource list [-json] [-config FILE]
       htcondor-iri resource status RESOURCE up|degraded|down|unknown [-reason TEXT] [-config FILE]
       htcondor-iri resource clear RESOURCE [-config FILE]
       htcondor-iri resource rename [-replace] [-config FILE] KIND/OLD KIND/NEW

Override a resource's current status in the API's status group, or clear
the override. While set, it replaces what the resource's probe and events
say. RESOURCE is a configured name or an id. The reason is public.
rename gives a renamed resource its old name's id (resource rename -h).
`

func runResource(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, resourceUsage)
		return 2
	}
	var err error
	switch args[0] {
	case "list":
		err = resourceList(args[1:], stdout, stderr)
	case "status":
		err = resourceStatus(args[1:], stdout, stderr)
	case "clear":
		err = resourceClear(args[1:], stdout, stderr)
	case "rename":
		err = resourceRename(args[1:], stdout, stderr)
	default:
		fmt.Fprint(stderr, resourceUsage)
		return 2
	}
	return exitCode(stderr, "resource "+args[0], err)
}

func resourceStatus(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("resource status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, resourceUsage); fs.PrintDefaults() }
	file := fs.String("config", "", "root HTCondor configuration file (default: $CONDOR_CONFIG)")
	reason := fs.String("reason", "", "why (public)")
	if err := fs.Parse(reorder(args)); err != nil {
		return err
	}
	if fs.NArg() != 2 {
		fs.Usage()
		return errUsage
	}
	e, err := cliSetup(*file, stdout, stderr)
	if err != nil {
		return err
	}
	o, err := e.admin.SetResourceStatus(e.ctx, e.caller(), fs.Arg(0), fs.Arg(1), *reason)
	if err != nil {
		return cliError(err)
	}
	fmt.Fprintf(stdout, "%s: %s until cleared\n", e.resourceName(o.ResourceID), o.Status)
	return nil
}

func resourceClear(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("resource clear", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, resourceUsage); fs.PrintDefaults() }
	file := fs.String("config", "", "root HTCondor configuration file (default: $CONDOR_CONFIG)")
	if err := fs.Parse(reorder(args)); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		fs.Usage()
		return errUsage
	}
	e, err := cliSetup(*file, stdout, stderr)
	if err != nil {
		return err
	}
	id, err := e.admin.ClearResourceStatus(e.ctx, e.caller(), fs.Arg(0))
	if err != nil {
		return cliError(err)
	}
	fmt.Fprintf(stdout, "%s: override cleared\n", e.resourceName(id))
	return nil
}

func resourceList(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("resource list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	file := fs.String("config", "", "root HTCondor configuration file (default: $CONDOR_CONFIG)")
	asJSON := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	e, err := cliSetup(*file, stdout, stderr)
	if err != nil {
		return err
	}
	st, err := e.store.ServiceState(e.ctx)
	if err != nil {
		return err
	}
	type row struct {
		Name     string          `json:"name"`
		ID       string          `json:"id"`
		Kind     string          `json:"kind"`
		Override *store.Override `json:"override"`
	}
	var rows []row
	for _, r := range e.cfg.Resources() {
		x := row{Name: r.Name, ID: r.ID, Kind: r.Kind}
		if i := slices.IndexFunc(st.Overrides, func(o store.Override) bool { return o.ResourceID == r.ID }); i >= 0 {
			x.Override = &st.Overrides[i]
		}
		rows = append(rows, x)
	}
	if *asJSON {
		return printJSON(stdout, rows)
	}
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tKIND\tID\tOVERRIDE\tREASON")
	for _, r := range rows {
		ov, why := "-", ""
		if r.Override != nil {
			ov, why = string(r.Override.Status), r.Override.Reason
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", r.Name, r.Kind, r.ID, ov, why)
	}
	return tw.Flush()
}

func modeInput(mode, message string) admin.ModeInput {
	return admin.ModeInput{Mode: mode, Message: message}
}
