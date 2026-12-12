package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/user"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/audit"

	"github.com/bbockelm/htcondor-iri/account/allocation"
	htcacct "github.com/bbockelm/htcondor-iri/account/htcondor"
	"github.com/bbockelm/htcondor-iri/condor"
	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/internal/daemoncmd"
	"github.com/bbockelm/htcondor-iri/internal/iriaudit"
	"github.com/bbockelm/htcondor-iri/internal/metrics"
	"github.com/bbockelm/htcondor-iri/store"
)

// ---- background work ----

var (
	backgroundMu sync.Mutex
	background   []func(ctx context.Context)
)

// runInBackground adds work the server runs, each in its own goroutine,
// until it stops (takeBackground).
func runInBackground(f func(ctx context.Context)) {
	backgroundMu.Lock()
	defer backgroundMu.Unlock()
	background = append(background, f)
}

// takeBackground returns the work the backends registered and forgets
// it. The server runs it once, on the outgoing limits' background lane
// (ratelimit.Background), and waits for it to end when it stops.
func takeBackground() []func(ctx context.Context) {
	backgroundMu.Lock()
	defer backgroundMu.Unlock()
	bg := background
	background = nil
	return bg
}

// discardBackground drops the work registered since takeBackground,
// and reports how much: a reconfig rebuilds the backends, and the work
// started with the server keeps running.
func discardBackground() int {
	backgroundMu.Lock()
	defer backgroundMu.Unlock()
	n := len(background)
	background = nil
	return n
}

// ---- the allocation tables over the server's connection ----

// allocationTables are the allocation tables, the mirror of the schedd's
// queue and history, and the history's log, all reached through conn's
// htcondordb locator and its outgoing limit: the client every backend
// uses.
func allocationTables(cfg *config.Config, conn *condor.Conn) (*allocation.Store, allocation.Mirror, allocation.HistoryLog) {
	return allocation.NewStore(store.Mirror{Locator: conn.Mirror(), Gate: conn.MirrorGate()}, cfg.Facility.ID),
		htcacct.LocatorMirror{Locator: conn.Mirror(), Gate: conn.MirrorGate()},
		htcacct.LocatorLog{Locator: conn.Mirror(), Gate: conn.MirrorGate()}
}

// reconcilerOptions are the reconciler's settings from cfg.
func reconcilerOptions(cfg *config.Config, st *allocation.Store, m allocation.Mirror, l allocation.HistoryLog, log *slog.Logger) allocation.ReconcilerOptions {
	return allocation.ReconcilerOptions{
		Store: st, Mirror: m, Log: l, Rule: cfg.Policy().Rule,
		PageSize:       cfg.Allocations.ReconcilePageSize,
		MaxPages:       cfg.Allocations.ReconcileMaxPages,
		FallbackWindow: cfg.Allocations.FallbackWindow,
		DepartedTTL:    cfg.Allocations.DepartedTTL,
		Logger:         log,
	}
}

// startReconciler registers the allocation reconciler as background
// work: it imports IRI_ACCOUNT_ALLOCATIONS (retrying each interval until
// that succeeds), then passes every IRI_ALLOCATION_RECONCILE_INTERVAL.
func startReconciler(cfg *config.Config, conn *condor.Conn, st *allocation.Store, mirror allocation.Mirror, hlog allocation.HistoryLog, m *metrics.Metrics, log *slog.Logger) error {
	o := reconcilerOptions(cfg, st, mirror, hlog, log)
	if m != nil {
		o.Observe = func(res allocation.PassResult, err error, took time.Duration) {
			var lag time.Duration
			if res.Behind && res.Checkpoint.LastHistoryTime > 0 {
				lag = time.Since(time.Unix(res.Checkpoint.LastHistoryTime, 0))
			}
			m.ReconcilePass(took, res.HistoryRead, res.Charged, lag, err)
		}
	}
	if cfg.Allocations.HoldIdleJobs {
		o.Enforcer = &allocation.HoldEnforcer{Store: st, Mirror: mirror, Holder: condorHolder{conn}, Policy: cfg.Policy(), Logger: log}
	}
	r, err := allocation.NewReconciler(o)
	if err != nil {
		return err
	}
	interval := cfg.Allocations.ReconcileInterval
	runInBackground(func(ctx context.Context) {
		if len(cfg.AccountAllocations) > 0 {
			t := time.NewTicker(interval)
			defer t.Stop()
			for {
				created, err := st.Import(ctx, cfg.AccountAllocations, cfg.ServiceUser, "IRI_ACCOUNT_ALLOCATIONS")
				if err == nil {
					if len(created) > 0 {
						log.Info("imported IRI_ACCOUNT_ALLOCATIONS", "projects", created)
					}
					break
				}
				log.Warn("cannot import IRI_ACCOUNT_ALLOCATIONS yet", "error", err)
				select {
				case <-ctx.Done():
					return
				case <-t.C:
				}
			}
		}
		r.Run(ctx, interval)
	})
	return nil
}

// condorHolder holds and releases jobs at the schedd as their owner.
type condorHolder struct{ conn *condor.Conn }

func (h condorHolder) act(ctx context.Context, owner, cons, reason string, release bool) (int, error) {
	uctx, err := h.conn.AsUser(ctx, owner)
	if err != nil {
		return 0, err
	}
	s, err := h.conn.Schedd(uctx)
	if err != nil {
		return 0, err
	}
	// The enforcer decides from the htcondordb mirror, which can lag the
	// schedd: the schedd acts only on jobs still in the state the action
	// applies to, and a job that has already moved on is not an error.
	var res *htcondor.JobActionResults
	if release {
		res, err = s.ReleaseJobs(uctx, "("+cons+") && JobStatus == 5", reason)
	} else {
		res, err = s.HoldJobs(uctx, "("+cons+") && JobStatus == 1", reason)
	}
	if err != nil {
		if nothingToDo(err) {
			return 0, nil
		}
		return 0, err
	}
	return res.Success, nil
}

// nothingToDo reports a job action the schedd refused only because there
// was nothing to do: no job matched, or the jobs were already in that state
// or gone. Schedds affected by HTCONDOR-2926 also report a meaningless
// "over a limit" count, which hold and release do not have, so it is not
// read either.
func nothingToDo(err error) bool {
	var refused *htcondor.JobActionRefusedError
	if !errors.As(err, &refused) {
		return false
	}
	r := refused.Results
	return r.Error == 0 && r.PermissionDenied == 0 && r.BadStatus == 0
}

func (h condorHolder) Hold(ctx context.Context, owner, cons, reason string) (int, error) {
	return h.act(ctx, owner, cons, reason, false)
}

func (h condorHolder) Release(ctx context.Context, owner, cons, reason string) (int, error) {
	return h.act(ctx, owner, cons, reason, true)
}

// ---- htcondor-iri allocation ----

// The allocation subcommands read and write the allocation tables in
// htcondordb as the server's own identity (IRI_SERVICE_USER), which the
// tables' owner knobs name: like the incident commands, they run as root
// co-located, or as htcondor-iri off-host.

// allocEnv is what an allocation subcommand works with.
type allocEnv struct {
	cfg    *config.Config
	store  *allocation.Store
	mirror allocation.Mirror
	hlog   allocation.HistoryLog
	holder allocation.Holder
	actor  string
	out    io.Writer
}

// openAllocations is replaced in tests.
var openAllocations = func(cfg *config.Config) (*allocation.Store, allocation.Mirror, allocation.HistoryLog, allocation.Holder, error) {
	var remote condor.Credentials
	if cfg.Topology == config.TopologyRemote {
		ks, err := openKeystore(context.Background(), cfg)
		if err != nil {
			return nil, nil, nil, nil, err
		}
		iss, err := newIssuer(cfg, ks)
		if err != nil {
			_ = ks.Close()
			return nil, nil, nil, nil, err
		}
		remote = iss
	}
	conn, err := condorConn(cfg, remote)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	if conn.Mirror() == nil {
		return nil, nil, nil, nil, errors.New("no htcondordb: set COLLECTOR_HOST or IRI_HTCONDORDB_ADDRESS")
	}
	st, m, l := allocationTables(cfg, conn)
	return st, m, l, condorHolder{conn}, nil
}

func allocSetup(file string, stdout io.Writer) (*allocEnv, error) {
	quietLibraries()
	cfg, err := loadConfigIDs(file)
	if err != nil {
		return nil, err
	}
	st, m, l, h, err := openAllocations(cfg)
	if err != nil {
		return nil, err
	}
	return &allocEnv{cfg: cfg, store: st, mirror: m, hlog: l, holder: h, actor: actor(), out: stdout}, nil
}

// actor names who runs the command, for the change records: the local
// account, and the account that used sudo, if any.
func actor() string {
	name := "uid " + strconv.Itoa(os.Getuid())
	if u, err := user.Current(); err == nil {
		name = u.Username
	}
	if s := os.Getenv("SUDO_USER"); s != "" && s != name {
		name += " (sudo by " + s + ")"
	}
	return name
}

func runAllocation(args []string, stdout, stderr io.Writer) int {
	usage := func() int {
		fmt.Fprintln(stderr, "usage: htcondor-iri allocation list|show|create|set|adjust|expire|delete|usage|reconcile-now [flags]   (-h for each)")
		return 2
	}
	if len(args) == 0 {
		return usage()
	}
	subs := map[string]func([]string, io.Writer, io.Writer) error{
		"list": allocList, "show": allocShow, "create": allocCreate, "set": allocSet,
		"adjust": allocAdjust, "expire": allocExpire, "delete": allocDelete,
		"usage": allocUsage, "reconcile-now": allocReconcile,
	}
	run, ok := subs[args[0]]
	if !ok {
		return usage()
	}
	if changes[args[0]] {
		run = reported(args[0], run)
	}
	if err := run(args[1:], stdout, stderr); err != nil {
		if errors.Is(err, flag.ErrHelp) || errors.Is(err, errUsage) {
			return 2
		}
		fmt.Fprintf(stderr, "htcondor-iri allocation %s: %v\n", args[0], err)
		return 1
	}
	return 0
}

// changes are the subcommands that change the allocation tables.
var changes = map[string]bool{"create": true, "set": true, "adjust": true, "expire": true, "delete": true, "reconcile-now": true}

// reported runs sub and then reports the change to the running server for
// its audit journal (app.iri.allocation): the subcommand, the id it
// printed, and its -project and -reason.
func reported(sub string, run func([]string, io.Writer, io.Writer) error) func([]string, io.Writer, io.Writer) error {
	return func(args []string, stdout, stderr io.Writer) error {
		var out bytes.Buffer
		err := run(args, io.MultiWriter(stdout, &out), stderr)
		if errors.Is(err, flag.ErrHelp) || errors.Is(err, errUsage) {
			return err
		}
		cfg, cerr := loadConfig(flagValue(args, "config"))
		if cerr != nil {
			return err
		}
		subject, _, _ := strings.Cut(strings.TrimSpace(out.String()), "\n")
		if sub == "reconcile-now" {
			subject = ""
		}
		e := daemoncmd.Event{Type: iriaudit.Allocation, Subject: subject, Details: map[string]any{"Action": sub}}
		if p := flagValue(args, "project"); p != "" {
			e.Details["Project"] = p
		}
		if r := flagValue(args, "reason"); r != "" {
			e.Details["ChangeReason"] = r
		}
		if err != nil {
			e.Outcome, e.Reason, e.Details["Failure"] = audit.OutcomeFailure, "failed", err.Error()
		}
		report(stderr, cfg, e)
		return err
	}
}

// flagValue is the value of -name (or --name, -name=V) in args, "" when
// absent.
func flagValue(args []string, name string) string {
	for i, a := range args {
		a = strings.TrimPrefix(strings.TrimPrefix(a, "-"), "-")
		if a == name && i+1 < len(args) {
			return args[i+1]
		}
		if v, ok := strings.CutPrefix(a, name+"="); ok {
			return v
		}
	}
	return ""
}

func allocFlags(name string, stderr io.Writer) (*flag.FlagSet, *string) {
	fs := flag.NewFlagSet("allocation "+name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	return fs, fs.String("config", "", "root HTCondor configuration file (default: $CONDOR_CONFIG)")
}

func cliCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), cliTimeout)
}

// listed is an allocation with its usage, as list and show print it.
type listed struct {
	allocation.Allocation
	Usage     allocation.Usage `json:"usage"`
	Limit     float64          `json:"limit"`
	Remaining float64          `json:"remaining"`
	Active    bool             `json:"active"`
}

func (e *allocEnv) listed(ctx context.Context, a allocation.Allocation) (listed, error) {
	u, err := e.store.AllocationUsage(ctx, a, "")
	if err != nil {
		return listed{}, err
	}
	limit := e.cfg.Policy().Limit(a)
	return listed{Allocation: a, Usage: u, Limit: allocation.Round(limit), Remaining: allocation.Round(limit - u.Committed()),
		Active: a.ActiveAt(time.Now())}, nil
}

func allocList(args []string, stdout, stderr io.Writer) error {
	fs, file := allocFlags("list", stderr)
	project := fs.String("project", "", "one project's allocations")
	all := fs.Bool("all", false, "include deleted allocations")
	asJSON := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	e, err := allocSetup(*file, stdout)
	if err != nil {
		return err
	}
	ctx, cancel := cliCtx()
	defer cancel()
	list, err := e.store.List(ctx, *project, *all)
	if err != nil {
		return err
	}
	rows := make([]listed, 0, len(list))
	for _, a := range list {
		l, err := e.listed(ctx, a)
		if err != nil {
			return err
		}
		rows = append(rows, l)
	}
	if *asJSON {
		return printJSON(stdout, rows)
	}
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tPROJECT\tAMOUNT\tUSED\tRESERVED\tREMAINING\tFROM\tUNTIL\tSTATE")
	for _, l := range rows {
		state := "active"
		switch {
		case l.Deleted:
			state = "deleted"
		case !l.Active && time.Now().Before(l.ValidFrom):
			state = "future"
		case !l.Active:
			state = "expired"
		}
		until := "-"
		if l.ValidUntil != nil {
			until = l.ValidUntil.Format(time.RFC3339)
		}
		fmt.Fprintf(tw, "%s\t%s\t%g\t%g\t%g\t%g\t%s\t%s\t%s\n", l.ID, l.Project, allocation.Round(l.Amount),
			allocation.Round(l.Usage.NodeHours), allocation.Round(l.Usage.Reserved), l.Remaining, l.ValidFrom.Format(time.RFC3339), until, state)
	}
	return tw.Flush()
}

// resolve finds the allocation an argument names: its id, or the project
// whose allocation is in force now.
func (e *allocEnv) resolve(ctx context.Context, arg string) (allocation.Allocation, error) {
	a, err := e.store.Get(ctx, arg)
	if err == nil || !errors.Is(err, allocation.ErrNotFound) {
		return a, err
	}
	a, ok, err := e.store.Active(ctx, arg, time.Now())
	if err != nil {
		return a, err
	}
	if !ok {
		return a, fmt.Errorf("no allocation %q, and no project of that name with an allocation in force", arg)
	}
	return a, nil
}

func allocShow(args []string, stdout, stderr io.Writer) error {
	fs, file := allocFlags("show", stderr)
	asJSON := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(reorder(args)); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "usage: htcondor-iri allocation show ID|PROJECT [-json]")
		return errUsage
	}
	e, err := allocSetup(*file, stdout)
	if err != nil {
		return err
	}
	ctx, cancel := cliCtx()
	defer cancel()
	a, err := e.resolve(ctx, fs.Arg(0))
	if err != nil {
		return err
	}
	l, err := e.listed(ctx, a)
	if err != nil {
		return err
	}
	changes, err := e.store.Changes(ctx, a.Project, "")
	if err != nil {
		return err
	}
	cp, err := e.store.Checkpoint(ctx)
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(stdout, struct {
			listed
			Changes    []allocation.Change   `json:"changes"`
			Checkpoint allocation.Checkpoint `json:"checkpoint"`
		}{l, changes, cp})
	}
	until := "open-ended"
	if a.ValidUntil != nil {
		until = a.ValidUntil.Format(time.RFC3339)
	}
	fmt.Fprintf(stdout, "Allocation  %s\nProject     %s\nAmount      %g node-hours\nLimit       %g node-hours (with the overdraft)\n",
		a.ID, a.Project, allocation.Round(a.Amount), l.Limit)
	fmt.Fprintf(stdout, "Window      %s to %s\n", a.ValidFrom.Format(time.RFC3339), until)
	if a.Deleted {
		fmt.Fprintln(stdout, "Deleted     yes")
	}
	if a.Note != "" {
		fmt.Fprintf(stdout, "Note        %s\n", a.Note)
	}
	fmt.Fprintf(stdout, "Used        %g node-hours: %d finished jobs, %g in adjustments, %d jobs in the queue (%g)\n",
		allocation.Round(l.Usage.NodeHours), l.Usage.Jobs, allocation.Round(l.Usage.Adjustments),
		l.Usage.RunningJobs, allocation.Round(l.Usage.RunningNodeHours))
	fmt.Fprintf(stdout, "Reserved    %g node-hours by %d queued jobs\n", allocation.Round(l.Usage.Reserved), l.Usage.ReservedJobs)
	fmt.Fprintf(stdout, "Remaining   %g node-hours\n", l.Remaining)
	if !cp.LastPass.IsZero() {
		fmt.Fprintf(stdout, "As of       %s (last reconciler pass)\n", cp.LastPass.Format(time.RFC3339))
	}
	fmt.Fprintf(stdout, "\nChanges to project %s:\n", a.Project)
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "TIME\tACTION\tACTOR\tDETAIL\tREASON")
	for _, c := range changes {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", c.Time.Format(time.RFC3339), c.Action, c.Actor, c.Detail, c.Reason)
	}
	return tw.Flush()
}

// timeFlag parses an optional time flag; "" is unset.
func timeFlag(v string) (*time.Time, error) {
	if v == "" {
		return nil, nil
	}
	t, err := parseTime(v, time.Now().UTC().Truncate(time.Second))
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func requireReason(reason string, stderr io.Writer, fs *flag.FlagSet) error {
	if strings.TrimSpace(reason) == "" {
		fmt.Fprintln(stderr, "-reason is required")
		fs.PrintDefaults()
		return errUsage
	}
	return nil
}

func allocCreate(args []string, stdout, stderr io.Writer) error {
	fs, file := allocFlags("create", stderr)
	project := fs.String("project", "", "project (the value of the accounting attribute; required)")
	amount := fs.Float64("amount", -1, "node-hours (required)")
	from := fs.String("from", "now", "start: now, +/-duration or RFC 3339")
	until := fs.String("until", "", "end: +/-duration or RFC 3339 (default: open-ended)")
	note := fs.String("note", "", "a note kept with the allocation")
	reason := fs.String("reason", "", "why (required; kept in the change record)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *project == "" || *amount < 0 || fs.NArg() != 0 {
		fs.Usage()
		return errUsage
	}
	if err := requireReason(*reason, stderr, fs); err != nil {
		return err
	}
	f, err := timeFlag(*from)
	if err != nil {
		return err
	}
	u, err := timeFlag(*until)
	if err != nil {
		return err
	}
	e, err := allocSetup(*file, stdout)
	if err != nil {
		return err
	}
	ctx, cancel := cliCtx()
	defer cancel()
	a, err := e.store.Create(ctx, allocation.Allocation{Project: *project, Amount: *amount, ValidFrom: *f, ValidUntil: u, Note: *note}, e.actor, *reason)
	if err != nil {
		return err
	}
	fmt.Fprintln(stdout, a.ID)
	return nil
}

func allocSet(args []string, stdout, stderr io.Writer) error {
	fs, file := allocFlags("set", stderr)
	amount := fs.String("amount", "", "new amount in node-hours")
	from := fs.String("from", "", "new start")
	until := fs.String("until", "", "new end, or none for open-ended")
	note := fs.String("note", "", "new note")
	reason := fs.String("reason", "", "why (required)")
	if err := fs.Parse(reorder(args)); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "usage: htcondor-iri allocation set ID|PROJECT [-amount N] [-from T] [-until T|none] [-note S] -reason R")
		return errUsage
	}
	if err := requireReason(*reason, stderr, fs); err != nil {
		return err
	}
	var u allocation.Update
	if *amount != "" {
		v, err := strconv.ParseFloat(*amount, 64)
		if err != nil {
			return fmt.Errorf("-amount %q is not a number", *amount)
		}
		u.Amount = &v
	}
	var err error
	if u.ValidFrom, err = timeFlag(*from); err != nil {
		return err
	}
	if *until == "none" {
		u.ClearUntil = true
	} else if u.ValidUntil, err = timeFlag(*until); err != nil {
		return err
	}
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "note" {
			u.Note = note
		}
	})
	e, err := allocSetup(*file, stdout)
	if err != nil {
		return err
	}
	ctx, cancel := cliCtx()
	defer cancel()
	a, err := e.resolve(ctx, fs.Arg(0))
	if err != nil {
		return err
	}
	if _, err := e.store.Set(ctx, a.ID, u, e.actor, *reason); err != nil {
		return err
	}
	fmt.Fprintln(stdout, a.ID)
	return nil
}

func allocAdjust(args []string, stdout, stderr io.Writer) error {
	fs, file := allocFlags("adjust", stderr)
	project := fs.String("project", "", "project (required)")
	credit := fs.Float64("credit", 0, "node-hours to give back")
	debit := fs.Float64("debit", 0, "node-hours to charge")
	reason := fs.String("reason", "", "why (required)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *project == "" || (*credit > 0) == (*debit > 0) || *credit < 0 || *debit < 0 || fs.NArg() != 0 {
		fmt.Fprintln(stderr, "usage: htcondor-iri allocation adjust -project P (-credit N | -debit N) -reason R")
		return errUsage
	}
	if err := requireReason(*reason, stderr, fs); err != nil {
		return err
	}
	e, err := allocSetup(*file, stdout)
	if err != nil {
		return err
	}
	ctx, cancel := cliCtx()
	defer cancel()
	en, err := e.store.Adjust(ctx, *project, *debit-*credit, e.actor, *reason)
	if err != nil {
		return err
	}
	fmt.Fprintln(stdout, en.Key)
	return nil
}

func allocExpire(args []string, stdout, stderr io.Writer) error {
	fs, file := allocFlags("expire", stderr)
	at := fs.String("at", "now", "when it ends")
	reason := fs.String("reason", "", "why (required)")
	if err := fs.Parse(reorder(args)); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "usage: htcondor-iri allocation expire ID|PROJECT [-at T] -reason R")
		return errUsage
	}
	if err := requireReason(*reason, stderr, fs); err != nil {
		return err
	}
	t, err := timeFlag(*at)
	if err != nil {
		return err
	}
	e, err := allocSetup(*file, stdout)
	if err != nil {
		return err
	}
	ctx, cancel := cliCtx()
	defer cancel()
	a, err := e.resolve(ctx, fs.Arg(0))
	if err != nil {
		return err
	}
	if _, err := e.store.Expire(ctx, a.ID, *t, e.actor, *reason); err != nil {
		return err
	}
	fmt.Fprintln(stdout, a.ID)
	return nil
}

func allocDelete(args []string, stdout, stderr io.Writer) error {
	fs, file := allocFlags("delete", stderr)
	reason := fs.String("reason", "", "why (required)")
	if err := fs.Parse(reorder(args)); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "usage: htcondor-iri allocation delete ID -reason R")
		return errUsage
	}
	if err := requireReason(*reason, stderr, fs); err != nil {
		return err
	}
	e, err := allocSetup(*file, stdout)
	if err != nil {
		return err
	}
	ctx, cancel := cliCtx()
	defer cancel()
	// Only by id: a project name could pick an allocation the operator
	// did not mean.
	if _, err := e.store.Delete(ctx, fs.Arg(0), e.actor, *reason); err != nil {
		return err
	}
	fmt.Fprintln(stdout, fs.Arg(0))
	return nil
}

func allocUsage(args []string, stdout, stderr io.Writer) error {
	fs, file := allocFlags("usage", stderr)
	project := fs.String("project", "", "project (required)")
	owner := fs.String("user", "", "one user's jobs only")
	entries := fs.Int("entries", 20, "ledger entries to print, newest first (0: none)")
	asJSON := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *project == "" || fs.NArg() != 0 {
		fs.Usage()
		return errUsage
	}
	e, err := allocSetup(*file, stdout)
	if err != nil {
		return err
	}
	ctx, cancel := cliCtx()
	defer cancel()
	now := time.Now()
	a, ok, err := e.store.Active(ctx, *project, now)
	if err != nil {
		return err
	}
	var u allocation.Usage
	if ok {
		u, err = e.store.AllocationUsage(ctx, a, *owner)
	} else {
		u, err = e.store.Usage(ctx, *project, *owner, time.Unix(0, 0), now.Add(24*time.Hour), now)
	}
	if err != nil {
		return err
	}
	var list []allocation.Entry
	if *entries > 0 {
		all, err := e.store.Entries(ctx, *project, 0)
		if err != nil {
			return err
		}
		for _, en := range all {
			if *owner == "" || strings.EqualFold(en.Owner, *owner) {
				list = append(list, en)
			}
			if len(list) >= *entries {
				break
			}
		}
	}
	running, err := e.store.Accruals(ctx, *project)
	if err != nil {
		return err
	}
	if *owner != "" {
		var mine []allocation.Accrual
		for _, r := range running {
			if strings.EqualFold(r.Owner, *owner) {
				mine = append(mine, r)
			}
		}
		running = mine
	}
	if *asJSON {
		return printJSON(stdout, struct {
			Project    string                 `json:"project"`
			Allocation *allocation.Allocation `json:"allocation,omitempty"`
			Usage      allocation.Usage       `json:"usage"`
			Entries    []allocation.Entry     `json:"entries"`
			Queue      []allocation.Accrual   `json:"queue"`
		}{*project, ptrIf(a, ok), u, list, running})
	}
	scope := "all time (no allocation in force)"
	if ok {
		scope = "allocation " + a.ID
	}
	fmt.Fprintf(stdout, "Project %s, %s: %g node-hours (%d finished jobs, %g in adjustments, %d jobs in the queue: %g); %g reserved by %d queued jobs\n",
		*project, scope, allocation.Round(u.NodeHours), u.Jobs, allocation.Round(u.Adjustments), u.RunningJobs, allocation.Round(u.RunningNodeHours),
		allocation.Round(u.Reserved), u.ReservedJobs)
	if len(list) > 0 {
		tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "\nCHARGED\tKIND\tUSER\tJOB\tNODE-HOURS\tREASON")
		for _, en := range list {
			job := "-"
			if en.Kind == allocation.KindJob {
				job = fmt.Sprintf("%d.%d", en.ClusterID, en.ProcID)
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%g\t%s\n", en.ChargedAt.Format(time.RFC3339), en.Kind, en.Owner, job, allocation.Round(en.NodeHours), en.Reason)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}
	return nil
}

func ptrIf[T any](v T, ok bool) *T {
	if !ok {
		return nil
	}
	return &v
}

func allocReconcile(args []string, stdout, stderr io.Writer) error {
	fs, file := allocFlags("reconcile-now", stderr)
	asJSON := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	e, err := allocSetup(*file, stdout)
	if err != nil {
		return err
	}
	log := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	o := reconcilerOptions(e.cfg, e.store, e.mirror, e.hlog, log)
	// The pass the server makes: with IRI_ALLOCATION_HOLD_IDLE_JOBS, it
	// holds and releases jobs too.
	if e.cfg.Allocations.HoldIdleJobs && e.holder != nil {
		o.Enforcer = &allocation.HoldEnforcer{Store: e.store, Mirror: e.mirror, Holder: e.holder, Policy: e.cfg.Policy(), Logger: log}
	}
	r, err := allocation.NewReconciler(o)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*cliTimeout)
	defer cancel()
	res, err := r.Pass(ctx)
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(stdout, res)
	}
	fmt.Fprintf(stdout, "read %d history records, charged %d jobs; %d jobs in the queue with usage, %d left the queue and are not in the history yet\n",
		res.HistoryRead, res.Charged, res.Queue, res.Departed)
	if res.Behind {
		fmt.Fprintln(stdout, "more history remains: run it again, or let the server's passes catch up")
	}
	return nil
}
