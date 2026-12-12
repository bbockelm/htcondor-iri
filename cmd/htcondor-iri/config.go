package main

import (
	"flag"
	"fmt"
	"io"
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
	printConfig(stdout, cfg)
	for _, w := range cfg.Warnings {
		fmt.Fprintf(stderr, "warning: %s\n", w)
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
	fmt.Fprintf(w, "facility:  %s (%s) %s\n", cfg.Facility.Name, cfg.Facility.ShortName, cfg.Facility.ID)
	fmt.Fprintf(w, "site:      %s %s\n", cfg.Site.Name, cfg.Site.ID)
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
	fmt.Fprintln(tw, "KIND\tNAME\tID\tDETAIL")
	for _, r := range cfg.Resources() {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", r.Kind, r.Name, r.ID, r.Detail)
	}
	_ = tw.Flush()
}
