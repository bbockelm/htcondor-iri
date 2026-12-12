package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/htcondor/golang-htcondor/audit"

	"github.com/bbockelm/htcondor-iri/condor"
	"github.com/bbockelm/htcondor-iri/internal/admin"
	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/internal/daemoncmd"
	"github.com/bbockelm/htcondor-iri/iri"
	"github.com/bbockelm/htcondor-iri/store"
)

// The admin subcommands (incident, event, mode, resource) run the admin
// operations (internal/admin) against htcondordb's iri_incidents,
// iri_events and iri_service tables, as the server's own identity
// (IRI_SERVICE_USER), which the tables' owner knobs name. Co-located, that
// identity's IDTOKEN is minted with the host's signing key, so they run as
// root (or whoever can read the key). Each operation's audit event goes to
// the running server (IRI_RECORD_EVENT).

const cliTimeout = 30 * time.Second

// cliEnv is what an admin subcommand works with.
type cliEnv struct {
	// ctx bounds the command's htcondordb calls (cliTimeout).
	ctx    context.Context
	cfg    *config.Config
	store  *store.Store
	admin  *admin.Service
	now    time.Time
	out    io.Writer
	errOut io.Writer
}

// openStore is replaced in tests.
var openStore = func(cfg *config.Config) (*store.Store, error) {
	if cfg.StatusStore == config.StatusStoreMemory {
		return nil, errors.New("IRI_STATUS_STORE = memory: the server keeps incidents, events and the service mode in its own memory, " +
			"which this command cannot reach; use the API or the web interface")
	}
	var remote condor.Credentials
	if cfg.Topology == config.TopologyRemote {
		// The keystore stays open for the life of the command.
		ks, err := openKeystore(context.Background(), cfg)
		if err != nil {
			return nil, err
		}
		iss, err := newIssuer(cfg, ks)
		if err != nil {
			_ = ks.Close()
			return nil, err
		}
		remote = iss
	}
	conn, err := condorConn(cfg, remote)
	if err != nil {
		return nil, err
	}
	return incidentStore(conn)
}

func cliSetup(file string, stdout, stderr io.Writer) (*cliEnv, error) {
	quietLibraries()
	cfg, err := loadConfigIDs(file)
	if err != nil {
		return nil, err
	}
	st, err := openStore(cfg)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), cliTimeout)
	_ = cancel // the command ends with the process
	e := &cliEnv{ctx: ctx, cfg: cfg, store: st, now: time.Now().UTC().Truncate(time.Second), out: stdout, errOut: stderr}
	e.admin, err = admin.New(admin.Options{
		Store:     st,
		Resources: adminResources(cfg),
		Record:    func(_ context.Context, ev audit.AppEvent) { report(stderr, cfg, reportOf(ev)) },
		Now:       func() time.Time { return e.now },
	})
	if err != nil {
		return nil, err
	}
	return e, nil
}

// caller is the CLI as the admin operations' caller.
func (e *cliEnv) caller() admin.Caller {
	return admin.Caller{Surface: admin.SurfaceCLI, User: actor()}
}

// reportOf is an admin operation's audit event as the CLI reports it to
// the server, which sets Actor, Peer and Details.Via itself.
func reportOf(ev audit.AppEvent) daemoncmd.Event {
	d := maps.Clone(ev.Details)
	delete(d, "Via")
	return daemoncmd.Event{Type: ev.Type, Outcome: ev.Outcome, Reason: ev.Reason, Subject: ev.Subject, Error: ev.Error, Details: d}
}

// cliError is err as the CLI prints it: an API error's detail, and the
// cause of a failure to reach htcondordb.
func cliError(err error) error {
	var ie *iri.Error
	if !errors.As(err, &ie) {
		return err
	}
	if ie.Err != nil {
		return fmt.Errorf("%s (%w)", strings.TrimSuffix(ie.Detail, "."), ie.Err)
	}
	return errors.New(ie.Detail)
}

// quietLibraries keeps the HTCondor client libraries' per-connection
// INFO lines (they log through slog's default logger) off the terminal.
func quietLibraries() {
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})))
}

// resourceID maps a configured resource name, or a resource id, to the id.
func (e *cliEnv) resourceID(arg string) (string, error) {
	var names []string
	for _, r := range e.cfg.Resources() {
		if strings.EqualFold(r.Name, arg) || r.ID == arg {
			return r.ID, nil
		}
		names = append(names, r.Name)
	}
	return "", fmt.Errorf("no resource %q (configured: %s)", arg, strings.Join(names, ", "))
}

func (e *cliEnv) resourceName(id string) string {
	for _, r := range e.cfg.Resources() {
		if r.ID == id {
			return r.Name
		}
	}
	return id
}

// listFlag collects a repeated flag.
type listFlag []string

func (l *listFlag) String() string { return strings.Join(*l, ",") }
func (l *listFlag) Set(v string) error {
	for _, x := range strings.Split(v, ",") {
		if x = strings.TrimSpace(x); x != "" {
			*l = append(*l, x)
		}
	}
	return nil
}

// parseTime reads "now", an RFC 3339 time, or a relative "+2h" / "-30m".
func parseTime(v string, now time.Time) (time.Time, error) {
	switch {
	case v == "now":
		return now, nil
	case strings.HasPrefix(v, "+") || strings.HasPrefix(v, "-"):
		d, err := time.ParseDuration(v)
		if err != nil {
			return time.Time{}, fmt.Errorf("%q: %w", v, err)
		}
		return now.Add(d), nil
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return time.Time{}, fmt.Errorf("%q is not now, +/-duration or an RFC 3339 time", v)
	}
	return t.UTC(), nil
}

func runIncident(args []string, stdout, stderr io.Writer) int {
	usage := func() int {
		fmt.Fprintln(stderr, "usage: htcondor-iri incident open|update|resolve|list [flags]   (-h for each)")
		return 2
	}
	if len(args) == 0 {
		return usage()
	}
	var run func([]string, io.Writer, io.Writer) error
	switch args[0] {
	case "open":
		run = incidentOpen
	case "update":
		run = incidentUpdate
	case "resolve":
		run = incidentResolve
	case "list":
		run = incidentList
	default:
		return usage()
	}
	if err := run(args[1:], stdout, stderr); err != nil {
		if errors.Is(err, flag.ErrHelp) || errors.Is(err, errUsage) {
			return 2
		}
		fmt.Fprintf(stderr, "htcondor-iri incident %s: %v\n", args[0], err)
		return 1
	}
	return 0
}

var errUsage = errors.New("usage")

func incidentOpen(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("incident open", flag.ContinueOnError)
	fs.SetOutput(stderr)
	file := fs.String("config", "", "root HTCondor configuration file (default: $CONDOR_CONFIG)")
	name := fs.String("name", "", "short name (required)")
	desc := fs.String("description", "", "what is happening")
	typ := fs.String("type", "unplanned", "planned, unplanned or reservation")
	st := fs.String("status", "down", "status of the affected resources: down, degraded, up or unknown")
	res := fs.String("resolution", "", "pending or unresolved (default: pending for a planned incident starting later, else unresolved)")
	start := fs.String("start", "now", "start: now, +/-duration or RFC 3339")
	end := fs.String("end", "", "expected end: +/-duration or RFC 3339 (default: open-ended)")
	var resources listFlag
	fs.Var(&resources, "resource", "affected resource, by configured name or id (repeatable; required)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *name == "" || len(resources) == 0 || fs.NArg() != 0 {
		fs.Usage()
		return errUsage
	}
	e, err := cliSetup(*file, stdout, stderr)
	if err != nil {
		return err
	}
	in := admin.IncidentInput{Name: *name, Description: *desc, Type: *typ, Status: *st, Resolution: *res, Resources: resources}
	if in.Start, err = e.optTime(*start); err != nil {
		return err
	}
	if in.End, err = e.optTime(*end); err != nil {
		return err
	}
	inc, err := e.admin.OpenIncident(e.ctx, e.caller(), in)
	if err != nil {
		return cliError(err)
	}
	fmt.Fprintln(stdout, inc.ID)
	return nil
}

// optTime parses a time flag; "" is nil.
func (e *cliEnv) optTime(v string) (*time.Time, error) {
	if v == "" {
		return nil, nil
	}
	t, err := parseTime(v, e.now)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// optString is a string flag as a change: nil when not given.
func optString(v string) *string {
	if v == "" {
		return nil
	}
	return &v
}

func incidentUpdate(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("incident update", flag.ContinueOnError)
	fs.SetOutput(stderr)
	file := fs.String("config", "", "root HTCondor configuration file (default: $CONDOR_CONFIG)")
	name := fs.String("name", "", "new name")
	desc := fs.String("description", "", "new description")
	typ := fs.String("type", "", "planned, unplanned or reservation")
	st := fs.String("status", "", "new status of the affected resources (records an event for each)")
	res := fs.String("resolution", "", "pending, unresolved or extended")
	start := fs.String("start", "", "new start")
	end := fs.String("end", "", "new expected end, or none")
	var resources listFlag
	fs.Var(&resources, "resource", "affected resource (repeatable; replaces the list)")
	if err := fs.Parse(reorder(args)); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "usage: htcondor-iri incident update ID [flags]")
		fs.PrintDefaults()
		return errUsage
	}
	e, err := cliSetup(*file, stdout, stderr)
	if err != nil {
		return err
	}
	ch := admin.IncidentChange{Name: optString(*name), Description: optString(*desc), Type: optString(*typ),
		Status: optString(*st), Resolution: optString(*res)}
	if ch.Start, err = e.optTime(*start); err != nil {
		return err
	}
	switch *end {
	case "":
	case "none":
		ch.SetEnd = true
	default:
		ch.SetEnd = true
		if ch.End, err = e.optTime(*end); err != nil {
			return err
		}
	}
	if len(resources) > 0 {
		ch.Resources = resources
	}
	inc, err := e.admin.UpdateIncident(e.ctx, e.caller(), fs.Arg(0), ch)
	if err != nil {
		return cliError(err)
	}
	fmt.Fprintln(stdout, inc.ID)
	return nil
}

func incidentResolve(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("incident resolve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	file := fs.String("config", "", "root HTCondor configuration file (default: $CONDOR_CONFIG)")
	res := fs.String("resolution", "completed", "completed or cancelled")
	end := fs.String("end", "now", "end time")
	st := fs.String("status", "up", "status of the resources once resolved")
	if err := fs.Parse(reorder(args)); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "usage: htcondor-iri incident resolve ID [flags]")
		fs.PrintDefaults()
		return errUsage
	}
	e, err := cliSetup(*file, stdout, stderr)
	if err != nil {
		return err
	}
	r := admin.Resolution{Resolution: *res, Status: *st}
	if r.End, err = e.optTime(*end); err != nil {
		return err
	}
	inc, err := e.admin.ResolveIncident(e.ctx, e.caller(), fs.Arg(0), r)
	if err != nil {
		return cliError(err)
	}
	fmt.Fprintln(stdout, inc.ID)
	return nil
}

func incidentList(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("incident list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	file := fs.String("config", "", "root HTCondor configuration file (default: $CONDOR_CONFIG)")
	all := fs.Bool("all", false, "include finished incidents")
	asJSON := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	e, err := cliSetup(*file, stdout, stderr)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), cliTimeout)
	defer cancel()
	list, err := e.store.Incidents(ctx)
	if err != nil {
		return err
	}
	if !*all {
		list = slices.DeleteFunc(list, func(in store.Incident) bool { return in.Finished(e.now) })
	}
	if *asJSON {
		return printJSON(stdout, list)
	}
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tTYPE\tSTATUS\tRESOLUTION\tSTART\tEND\tRESOURCES\tNAME")
	for _, in := range list {
		names := make([]string, 0, len(in.ResourceIDs))
		for _, r := range in.ResourceIDs {
			names = append(names, e.resourceName(r))
		}
		endStr := "-"
		if in.End != nil {
			endStr = in.End.Format(time.RFC3339)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", in.ID, in.Type, in.Status, in.Resolution,
			in.Start.Format(time.RFC3339), endStr, strings.Join(names, ","), in.Name)
	}
	return tw.Flush()
}

func printJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// reorder moves leading positional arguments after the flags, so both
// "update ID -status up" and "update -status up ID" parse.
func reorder(args []string) []string {
	var pos, flags []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "-") {
			pos = append(pos, a)
			continue
		}
		flags = append(flags, a)
		if !strings.Contains(a, "=") && i+1 < len(args) && !isBoolFlag(a) {
			flags = append(flags, args[i+1])
			i++
		}
	}
	return append(flags, pos...)
}

func isBoolFlag(a string) bool {
	a = strings.TrimLeft(a, "-")
	return a == "all" || a == "json" || a == "h" || a == "help"
}
