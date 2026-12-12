package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/google/uuid"
	"github.com/htcondor/golang-htcondor/audit"

	"github.com/bbockelm/htcondor-iri/api"
	"github.com/bbockelm/htcondor-iri/condor"
	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/internal/daemoncmd"
	"github.com/bbockelm/htcondor-iri/internal/iriaudit"
	"github.com/bbockelm/htcondor-iri/store"
)

// The incident and event subcommands write the iri_incidents and
// iri_events tables in htcondordb, as the server's own identity
// (IRI_SERVICE_USER), which the tables' owner knobs name. Co-located, that
// identity's IDTOKEN is minted with the host's signing key, so they run as
// root (or whoever can read the key).

const cliTimeout = 30 * time.Second

// cliEnv is what an incident or event subcommand works with.
type cliEnv struct {
	cfg    *config.Config
	store  *store.Store
	now    time.Time
	out    io.Writer
	errOut io.Writer
}

// openStore is replaced in tests.
var openStore = func(cfg *config.Config) (*store.Store, error) {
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
	return &cliEnv{cfg: cfg, store: st, now: time.Now().UTC().Truncate(time.Second), out: stdout, errOut: stderr}, nil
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

func oneOf[T ~string](what, v string, allowed []T) (T, error) {
	if slices.Contains(allowed, T(v)) {
		return T(v), nil
	}
	return "", fmt.Errorf("%s %q is not one of %v", what, v, allowed)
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

// statusEvents is one event per resource recording status at t.
func statusEvents(in store.Incident, t time.Time, what string) []store.Event {
	evs := make([]store.Event, 0, len(in.ResourceIDs))
	for _, r := range in.ResourceIDs {
		evs = append(evs, store.Event{
			ID:           uuid.NewString(),
			Name:         in.Name,
			Description:  what,
			Status:       in.Status,
			OccurredAt:   t,
			LastModified: t,
			ResourceID:   r,
			IncidentID:   in.ID,
		})
	}
	return evs
}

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
	in := store.Incident{ID: uuid.NewString(), Name: *name, Description: *desc, LastModified: e.now}
	if in.Type, err = oneOf("type", *typ, store.Types); err != nil {
		return err
	}
	if in.Status, err = oneOf("status", *st, store.Statuses); err != nil {
		return err
	}
	if in.Start, err = parseTime(*start, e.now); err != nil {
		return err
	}
	if *end != "" {
		t, err := parseTime(*end, e.now)
		if err != nil {
			return err
		}
		in.End = &t
	}
	switch {
	case *res != "":
		if in.Resolution, err = oneOf("resolution", *res, []api.Resolution{api.ResolutionPending, api.ResolutionUnresolved}); err != nil {
			return err
		}
	case in.Type == api.Planned && in.Start.After(e.now):
		in.Resolution = api.ResolutionPending
	default:
		in.Resolution = api.ResolutionUnresolved
	}
	for _, r := range resources {
		id, err := e.resourceID(r)
		if err != nil {
			return err
		}
		if !slices.Contains(in.ResourceIDs, id) {
			in.ResourceIDs = append(in.ResourceIDs, id)
		}
	}
	return e.write("open", in, statusEvents(in, in.Start, "Incident opened: "+string(in.Status)))
}

// write stores the incident, then its events, and reports the change
// (action open, update or resolve) to the running server.
func (e *cliEnv) write(action string, in store.Incident, evs []store.Event) error {
	ctx, cancel := context.WithTimeout(context.Background(), cliTimeout)
	defer cancel()
	ev := daemoncmd.Event{Type: iriaudit.Incident, Subject: in.ID, Details: map[string]any{
		"Action": action, "Status": string(in.Status), "Resolution": string(in.Resolution),
		"Resources": strings.Join(in.ResourceIDs, ","), "Events": int64(len(evs)),
	}}
	if err := e.store.PutIncident(ctx, in); err != nil {
		ev.Outcome, ev.Reason = audit.OutcomeFailure, "store_failed"
		report(e.errOut, e.cfg, ev)
		return err
	}
	if err := e.store.PutEvents(ctx, evs...); err != nil {
		ev.Outcome, ev.Reason = audit.OutcomeFailure, "events_not_stored"
		report(e.errOut, e.cfg, ev)
		return fmt.Errorf("incident %s stored, but its events were not: %w", in.ID, err)
	}
	report(e.errOut, e.cfg, ev)
	fmt.Fprintln(e.out, in.ID)
	return nil
}

func (e *cliEnv) incident(id string) (store.Incident, error) {
	ctx, cancel := context.WithTimeout(context.Background(), cliTimeout)
	defer cancel()
	return e.store.Incident(ctx, id)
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
	in, err := e.incident(fs.Arg(0))
	if err != nil {
		return err
	}
	statusChanged := false
	if *name != "" {
		in.Name = *name
	}
	if *desc != "" {
		in.Description = *desc
	}
	if *typ != "" {
		if in.Type, err = oneOf("type", *typ, store.Types); err != nil {
			return err
		}
	}
	if *st != "" {
		s, err := oneOf("status", *st, store.Statuses)
		if err != nil {
			return err
		}
		statusChanged = s != in.Status
		in.Status = s
	}
	if *res != "" {
		if in.Resolution, err = oneOf("resolution", *res, []api.Resolution{api.ResolutionPending, api.ResolutionUnresolved, api.ResolutionExtended}); err != nil {
			return fmt.Errorf("%w (use resolve to close an incident)", err)
		}
	}
	if *start != "" {
		if in.Start, err = parseTime(*start, e.now); err != nil {
			return err
		}
	}
	switch *end {
	case "":
	case "none":
		in.End = nil
	default:
		t, err := parseTime(*end, e.now)
		if err != nil {
			return err
		}
		in.End = &t
	}
	if len(resources) > 0 {
		in.ResourceIDs = nil
		for _, r := range resources {
			id, err := e.resourceID(r)
			if err != nil {
				return err
			}
			if !slices.Contains(in.ResourceIDs, id) {
				in.ResourceIDs = append(in.ResourceIDs, id)
			}
		}
	}
	in.LastModified = e.now
	var evs []store.Event
	if statusChanged {
		at := e.now
		if in.Start.After(at) {
			at = in.Start
		}
		evs = statusEvents(in, at, "Status changed to "+string(in.Status))
	}
	return e.write("update", in, evs)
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
	in, err := e.incident(fs.Arg(0))
	if err != nil {
		return err
	}
	if in.Resolution, err = oneOf("resolution", *res, []api.Resolution{api.ResolutionCompleted, api.ResolutionCancelled}); err != nil {
		return err
	}
	if in.Status, err = oneOf("status", *st, store.Statuses); err != nil {
		return err
	}
	t, err := parseTime(*end, e.now)
	if err != nil {
		return err
	}
	if t.Before(in.Start) {
		t = in.Start
	}
	in.End = &t
	in.LastModified = e.now
	return e.write("resolve", in, statusEvents(in, t, "Incident resolved ("+string(in.Resolution)+"): "+string(in.Status)))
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
