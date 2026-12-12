package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"

	"github.com/htcondor/golang-htcondor/audit"

	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/internal/daemoncmd"
	"github.com/bbockelm/htcondor-iri/internal/iriaudit"
	"github.com/bbockelm/htcondor-iri/internal/safefs"
)

const resourceRenameUsage = `usage: htcondor-iri resource rename [-replace] [-config FILE] KIND/OLD KIND/NEW

Gives the id of the resource configured as OLD to the one now configured
as NEW, in ids.json in IRI_STATE_DIR: incidents, events, jobs and saved
ids that name it keep finding it. KIND is compute or filesystem. Rename
the resource in the configuration (IRI_COMPUTE_RESOURCES or
IRI_FILESYSTEMS and its knobs) first; the server uses the id after
condor_reconfig or a restart. -replace discards an id NEW has already.
`

func resourceRename(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("resource rename", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, resourceRenameUsage); fs.PrintDefaults() }
	file := fs.String("config", "", "root HTCondor configuration file (default: $CONDOR_CONFIG)")
	replace := fs.Bool("replace", false, "discard the id NEW has already")
	if err := fs.Parse(reorder(args)); err != nil {
		return err
	}
	if fs.NArg() != 2 {
		fs.Usage()
		return errUsage
	}
	fromKind, fromName, err := config.ParseIDKey(fs.Arg(0))
	if err != nil {
		return err
	}
	toKind, toName, err := config.ParseIDKey(fs.Arg(1))
	if err != nil {
		return err
	}
	from, to := config.IDKey(fromKind, fromName), config.IDKey(toKind, toName)
	switch {
	case fromKind != toKind:
		return fmt.Errorf("%s and %s are different kinds of resource", from, to)
	case from == to:
		return fmt.Errorf("%s and %s are the same resource", from, to)
	}
	quietLibraries()
	cfg, err := loadConfig(*file)
	if err != nil {
		return err
	}
	list := "IRI_COMPUTE_RESOURCES"
	if fromKind == config.KindFilesystem {
		list = "IRI_FILESYSTEMS"
	}
	if _, ok := cfg.ID(from); ok {
		return fmt.Errorf("%s is still in %s: rename it there first", from, list)
	}
	target, ok := cfg.ID(to)
	if !ok {
		return fmt.Errorf("%s is not in %s", to, list)
	}
	o, err := stateOwner(context.Background(), cfg)
	if err != nil {
		return err
	}
	if err := safefs.EnsureDir(cfg.StateDir, 0o700, o); err != nil {
		return fmt.Errorf("IRI_STATE_DIR: %w", err)
	}

	ev := daemoncmd.Event{Type: iriaudit.ResourceRename, Details: map[string]any{"From": from, "To": to}}
	// Without an entry, OLD had the id derived from the short name, as
	// before ids.json existed.
	fromID := config.ResourceID(cfg.Facility.ShortName, fromKind, fromName)
	id, replaced, err := config.IDStore{Path: cfg.IDsPath()}.Rename(from, to, fromID, *replace)
	if errors.Is(err, config.ErrIDTaken) {
		err = fmt.Errorf("%w; -replace discards it, and anything that names it no longer finds %s", err, to)
	}
	ev.Subject = id
	if replaced != "" {
		ev.Details["Replaced"] = replaced
	}
	if err != nil {
		ev.Outcome, ev.Reason, ev.Details["Failure"] = audit.OutcomeFailure, "failed", err.Error()
		report(stderr, cfg, ev)
		return err
	}
	if o.Chown {
		if err := safefs.ChownFiles(cfg.StateDir, o, config.IDsFileName, config.IDsFileName+".lock"); err != nil {
			fmt.Fprintf(stderr, "htcondor-iri resource rename: %v\n", err)
		}
	}
	report(stderr, cfg, ev)
	fmt.Fprintf(stdout, "%s: %s (was %s's)\n", to, id, from)
	if replaced != "" {
		fmt.Fprintf(stdout, "discarded %s's previous id %s\n", to, replaced)
	}
	if target.Source == config.IDOverride {
		fmt.Fprintf(stdout, "%s sets %s's id to %s, and wins over %s\n", target.Knob(), to, target.ID, config.IDsFileName)
	}
	fmt.Fprintln(stdout, "the server uses it after condor_reconfig or a restart")
	return nil
}
