package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"text/tabwriter"
	"time"

	"github.com/bbockelm/htcondor-iri/internal/admin"
	"github.com/bbockelm/htcondor-iri/store"
)

func runEvent(args []string, stdout, stderr io.Writer) int {
	usage := func() int {
		fmt.Fprintln(stderr, "usage: htcondor-iri event add|list [flags]   (-h for each)")
		return 2
	}
	if len(args) == 0 {
		return usage()
	}
	var run func([]string, io.Writer, io.Writer) error
	switch args[0] {
	case "add":
		run = eventAdd
	case "list":
		run = eventList
	default:
		return usage()
	}
	if err := run(args[1:], stdout, stderr); err != nil {
		if errors.Is(err, flag.ErrHelp) || errors.Is(err, errUsage) {
			return 2
		}
		fmt.Fprintf(stderr, "htcondor-iri event %s: %v\n", args[0], err)
		return 1
	}
	return 0
}

func eventAdd(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("event add", flag.ContinueOnError)
	fs.SetOutput(stderr)
	file := fs.String("config", "", "root HTCondor configuration file (default: $CONDOR_CONFIG)")
	resource := fs.String("resource", "", "the resource, by configured name or id (required)")
	st := fs.String("status", "", "the resource's status: up, degraded, down or unknown (required)")
	incident := fs.String("incident", "", "the incident the event belongs to")
	name := fs.String("name", "", "short name")
	desc := fs.String("description", "", "what happened")
	at := fs.String("at", "now", "when: now, +/-duration or RFC 3339")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *resource == "" || *st == "" || fs.NArg() != 0 {
		fs.Usage()
		return errUsage
	}
	e, err := cliSetup(*file, stdout, stderr)
	if err != nil {
		return err
	}
	in := admin.EventInput{Resource: *resource, Status: *st, Incident: *incident, Name: *name, Description: *desc}
	if in.At, err = e.optTime(*at); err != nil {
		return err
	}
	ev, err := e.admin.AddEvent(e.ctx, e.caller(), in)
	if err != nil {
		return cliError(err)
	}
	fmt.Fprintln(stdout, ev.ID)
	return nil
}

func eventList(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("event list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	file := fs.String("config", "", "root HTCondor configuration file (default: $CONDOR_CONFIG)")
	incident := fs.String("incident", "", "only this incident's events")
	resource := fs.String("resource", "", "only this resource's events")
	asJSON := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	e, err := cliSetup(*file, stdout, stderr)
	if err != nil {
		return err
	}
	rid := ""
	if *resource != "" {
		if rid, err = e.resourceID(*resource); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), cliTimeout)
	defer cancel()
	list, err := e.store.Events(ctx)
	if err != nil {
		return err
	}
	list = slices.DeleteFunc(list, func(ev store.Event) bool {
		return (*incident != "" && ev.IncidentID != *incident) || (rid != "" && ev.ResourceID != rid)
	})
	if *asJSON {
		return printJSON(stdout, list)
	}
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tOCCURRED\tRESOURCE\tSTATUS\tINCIDENT\tNAME")
	for _, ev := range list {
		inc := ev.IncidentID
		if inc == "" {
			inc = "-"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", ev.ID, ev.OccurredAt.Format(time.RFC3339), e.resourceName(ev.ResourceID), ev.Status, inc, ev.Name)
	}
	return tw.Flush()
}
