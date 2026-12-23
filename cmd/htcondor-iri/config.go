package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	iofs "io/fs"
	"text/tabwriter"

	"github.com/bbockelm/htcondor-iri/internal/config"
)

// loadConfig reads the configuration from file, or from CONDOR_CONFIG
// when file is empty.
func loadConfig(file string) (*config.Config, error) {
	if file != "" {
		return config.LoadFile(file)
	}
	return config.Load()
}

func runConfig(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "check" {
		fmt.Fprintln(stderr, "usage: htcondor-iri config check [-config FILE]")
		return 2
	}
	fs := flag.NewFlagSet("config check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	file := fs.String("config", "", "root HTCondor configuration file (default: $CONDOR_CONFIG)")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	cfg, err := loadConfig(*file)
	if err != nil {
		fmt.Fprintf(stderr, "htcondor-iri config check: %v\n", err)
		return 1
	}
	// The ids as the server would publish them; nothing is written.
	idsRead := true
	if err := cfg.ResolveIDs(false); err != nil {
		if !errors.Is(err, iofs.ErrPermission) {
			fmt.Fprintf(stderr, "htcondor-iri config check: %v\n", err)
			return 1
		}
		idsRead = false
		cfg.Warnings = append(cfg.Warnings, fmt.Sprintf("%v: the ids shown are the derived ones; run as root or %s to see those in effect", err, cfg.ServiceUser))
	}
	printConfig(stdout, cfg)
	for _, w := range cfg.Warnings {
		fmt.Fprintf(stderr, "warning: %s\n", w)
	}
	if idsRead {
		quietLibraries()
		orphans, err := orphanedIDs(context.Background(), cfg)
		for _, o := range orphans {
			fmt.Fprintf(stderr, "warning: %s\n  fix: %s\n", o, o.Fix)
		}
		if err != nil {
			fmt.Fprintf(stderr, "warning: resource ids not checked against the stored records: %v\n", err)
		}
	}
	if err := cfg.TLSError(); err != nil {
		fmt.Fprintf(stderr, "htcondor-iri config check: %v\n", err)
		return 1
	}
	return 0
}

func printConfig(w io.Writer, cfg *config.Config) {
	fmt.Fprintf(w, "backend:   %s\n", cfg.Backend)
	fmt.Fprintf(w, "topology:  %s\n", cfg.Topology)
	if cfg.Topology == config.TopologyRemote {
		fmt.Fprintf(w, "users:     %s\n", userCredentialsLine(cfg))
	}
	if s := joinNonEmpty(" ", cfg.ScheddName, cfg.ScheddAddress); s != "" {
		fmt.Fprintf(w, "schedd:    %s\n", s)
	}
	fmt.Fprintf(w, "listen:    %s", cfg.Listen)
	fmt.Fprintln(w)
	if cfg.TLSCertFile != "" {
		fmt.Fprintf(w, "tls:       %s %s (%s)\n", cfg.TLSCertFile, cfg.TLSKeyFile, cfg.TLSSource)
	} else {
		fmt.Fprintln(w, "tls:       none (plain HTTP)")
	}
	if cfg.PublicURL != "" {
		fmt.Fprintf(w, "public:    %s\n", cfg.PublicURL)
	}
	if len(cfg.TrustedProxies) > 0 {
		fmt.Fprint(w, "proxies:  ")
		for _, p := range cfg.TrustedProxies {
			fmt.Fprintf(w, " %s", p)
		}
		fmt.Fprintln(w)
	}
	fmt.Fprintf(w, "facility:  %s (%s) %s%s\n", cfg.Facility.Name, cfg.Facility.ShortName, cfg.Facility.ID, sourceOf(cfg, config.KeyFacility))
	fmt.Fprintf(w, "site:      %s %s%s\n", cfg.Site.Name, cfg.Site.ID, sourceOf(cfg, config.KeySite))
	if len(cfg.AuthProviders) > 0 {
		fmt.Fprint(w, "auth:     ")
		for _, a := range cfg.AuthProviders {
			fmt.Fprintf(w, " %s(%s)", a.Name, a.Type)
		}
		fmt.Fprintln(w)
	}
	fmt.Fprintf(w, "account:   %s\n", cfg.AccountSource)
	fmt.Fprintln(w)
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "KIND\tNAME\tID\tDETAIL\tID FROM")
	for _, r := range cfg.Resources() {
		from := ""
		if e, ok := cfg.ID(config.IDKey(r.Kind, r.Name)); ok {
			from = idSource(e)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", r.Kind, r.Name, r.ID, r.Detail, from)
	}
	_ = tw.Flush()
}

// sourceOf is " (from <where>)" for key's id, "" without one.
func sourceOf(cfg *config.Config, key string) string {
	if e, ok := cfg.ID(key); ok {
		return " (from " + idSource(e) + ")"
	}
	return ""
}
