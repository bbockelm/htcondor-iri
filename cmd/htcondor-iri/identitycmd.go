package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"text/tabwriter"
	"time"

	"github.com/htcondor/golang-htcondor/audit"

	"github.com/bbockelm/htcondor-iri/account/directory"
	"github.com/bbockelm/htcondor-iri/auth"
	"github.com/bbockelm/htcondor-iri/condor"
	"github.com/bbockelm/htcondor-iri/identity"
	"github.com/bbockelm/htcondor-iri/internal/admin"
	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/internal/suspension"
	"github.com/bbockelm/htcondor-iri/store"
)

// The identity subcommands run the identity links' admin operations
// against htcondordb's iri_identity_links table as the server's own
// identity, as the incident commands do; each link and unlink is reported
// to the running server's audit journal.

// linkEnv is what the identity commands work with.
type linkEnv struct {
	db identity.DB
	// directory is the account directory (the schedd's user records), nil
	// when the CLI cannot reach the schedd.
	directory directory.Backend
}

// openLinks is replaced in tests.
var openLinks = func(cfg *config.Config) (linkEnv, error) {
	if cfg.StatusStore == config.StatusStoreMemory {
		return linkEnv{}, errors.New("IRI_STATUS_STORE = memory: the server keeps identity links in its own memory, " +
			"which this command cannot reach; use the API or the web interface")
	}
	var remote condor.Credentials
	if cfg.Topology == config.TopologyRemote {
		ks, err := openKeystore(context.Background(), cfg)
		if err != nil {
			return linkEnv{}, err
		}
		iss, err := newIssuer(cfg, ks)
		if err != nil {
			_ = ks.Close()
			return linkEnv{}, err
		}
		remote = iss
	}
	conn, err := condorConn(cfg, remote)
	if err != nil {
		return linkEnv{}, err
	}
	if conn.Mirror() == nil {
		return linkEnv{}, errors.New("no htcondordb: set COLLECTOR_HOST or IRI_HTCONDORDB_ADDRESS")
	}
	be, err := directoryBackend(cfg, &conditionalConn{c: conn}, slog.New(slog.DiscardHandler))
	if err != nil {
		return linkEnv{}, err
	}
	return linkEnv{db: store.Mirror{Locator: conn.Mirror(), Gate: conn.MirrorGate()}, directory: be}, nil
}

// identityCLI is the admin layer for the identity commands.
type identityCLI struct {
	ctx   context.Context
	cfg   *config.Config
	env   linkEnv
	admin *admin.Service
	out   io.Writer
}

func identitySetup(file string, stdout, stderr io.Writer) (*identityCLI, error) {
	quietLibraries()
	cfg, err := loadConfigIDs(file)
	if err != nil {
		return nil, err
	}
	env, err := openLinks(cfg)
	if err != nil {
		return nil, err
	}
	// The chain is built from the configuration alone: it contacts no
	// issuer, and says which providers take links.
	var chain *auth.Chain
	if len(cfg.AuthProviders) > 0 {
		if chain, err = auth.FromConfig(cfg.Param, auth.WithLogger(slog.New(slog.DiscardHandler))); err != nil {
			return nil, err
		}
	}
	record := func(_ context.Context, ev audit.AppEvent) { report(stderr, cfg, reportOf(ev)) }
	guard := &suspension.Guard{}
	if cfg.Directory.Check && env.directory != nil {
		c, err := directory.New(directory.Options{Backend: env.directory, TTL: time.Minute, MaxStale: time.Minute, Required: cfg.Directory.Required})
		if err != nil {
			return nil, err
		}
		guard.Checker = c
	}
	links := identity.NewStore(env.db, -1, nil)
	ip := &identityParts{links: links, guard: guard}
	chainFn := func() *auth.Chain { return chain }
	ip.linker = identity.NewLinker(identity.LinkerOptions{
		Store: links,
		Reserved: func() identity.Reserved {
			if chain != nil {
				return chain.Reserved()
			}
			return identity.ReservedFrom(identity.Lookup(cfg.Param), cfg.ServiceUser)
		},
		Enabled: func(p string) (string, bool) {
			if chain == nil {
				return "", false
			}
			ls, ok := chain.LinkSettings(p)
			return ls.Issuer, ok && ls.Enabled
		},
		Standing: guard.Standing,
		Record:   record,
	})
	adm, err := admin.New(admin.Options{Store: store.New(env.db.(store.DB)), Identities: ip.adminIdentities(chainFn), Record: record})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), cliTimeout)
	_ = cancel // the command ends with the process
	return &identityCLI{ctx: ctx, cfg: cfg, env: env, admin: adm, out: stdout}, nil
}

func (e *identityCLI) caller() admin.Caller {
	return admin.Caller{Surface: admin.SurfaceCLI, User: actor()}
}

const identityUsage = "usage: htcondor-iri identity list|link|unlink [flags]   (-h for each)"

func runIdentity(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, identityUsage)
		return 2
	}
	var run func([]string, io.Writer, io.Writer) error
	switch args[0] {
	case "list":
		run = identityList
	case "link":
		run = identityLink
	case "unlink":
		run = identityUnlink
	default:
		fmt.Fprintln(stderr, identityUsage)
		return 2
	}
	if err := run(args[1:], stdout, stderr); err != nil {
		if errors.Is(err, flag.ErrHelp) || errors.Is(err, errUsage) {
			return 2
		}
		fmt.Fprintf(stderr, "htcondor-iri identity %s: %v\n", args[0], err)
		return 1
	}
	return 0
}

func identityList(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("identity list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	file := fs.String("config", "", "root HTCondor configuration file (default: $CONDOR_CONFIG)")
	user := fs.String("user", "", "only this account's links")
	issuer := fs.String("issuer", "", "only this issuer's links")
	orphans := fs.Bool("orphans", false, "only links whose account has no record at the schedd")
	asJSON := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		fs.Usage()
		return errUsage
	}
	e, err := identitySetup(*file, stdout, stderr)
	if err != nil {
		return err
	}
	links, err := e.admin.ListIdentities(e.ctx, *user, *issuer)
	if err != nil {
		return cliError(err)
	}
	if *orphans {
		if e.env.directory == nil {
			return errors.New("-orphans needs the schedd's user records, which this command cannot read")
		}
		var out []identity.Link
		present := map[string]bool{}
		for _, l := range links {
			p, seen := present[l.User]
			if !seen {
				rec, err := e.env.directory.Lookup(e.ctx, l.User)
				if err != nil {
					return fmt.Errorf("reading %s's record: %w", l.User, err)
				}
				p = rec.Present
				present[l.User] = p
			}
			if !p {
				out = append(out, l)
			}
		}
		links = out
	}
	if *asJSON {
		if links == nil {
			links = []identity.Link{}
		}
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(links)
	}
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tUSER\tPROVIDER\tISSUER\tSUBJECT\tVIA\tLINKED")
	for _, l := range links {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", l.ID, l.User, l.Provider, l.Issuer, l.Subject, l.Via, l.LinkedAt.UTC().Format(time.RFC3339))
	}
	return tw.Flush()
}

func identityLink(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("identity link", flag.ContinueOnError)
	fs.SetOutput(stderr)
	file := fs.String("config", "", "root HTCondor configuration file (default: $CONDOR_CONFIG)")
	user := fs.String("user", "", "the local account (required)")
	provider := fs.String("provider", "", "the provider (an IRI_AUTH_PROVIDERS entry with LINKS = true); this or -issuer")
	issuer := fs.String("issuer", "", "the identity's issuer; this or -provider")
	subject := fs.String("subject", "", "the identity's subject (required)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *user == "" || *subject == "" || (*provider == "" && *issuer == "") || fs.NArg() != 0 {
		fs.Usage()
		return errUsage
	}
	e, err := identitySetup(*file, stdout, stderr)
	if err != nil {
		return err
	}
	l, err := e.admin.LinkIdentity(e.ctx, e.caller(), admin.LinkInput{User: *user, Provider: *provider, Issuer: *issuer, Subject: *subject})
	if err != nil {
		return cliError(err)
	}
	fmt.Fprintln(stdout, l.ID)
	return nil
}

func identityUnlink(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("identity unlink", flag.ContinueOnError)
	fs.SetOutput(stderr)
	file := fs.String("config", "", "root HTCondor configuration file (default: $CONDOR_CONFIG)")
	if err := fs.Parse(reorder(args)); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "usage: htcondor-iri identity unlink ID [flags]")
		fs.PrintDefaults()
		return errUsage
	}
	e, err := identitySetup(*file, stdout, stderr)
	if err != nil {
		return err
	}
	l, err := e.admin.UnlinkIdentity(e.ctx, e.caller(), fs.Arg(0))
	if err != nil {
		return cliError(err)
	}
	fmt.Fprintf(stdout, "unlinked %s %s from %s\n", l.Issuer, l.Subject, l.User)
	return nil
}
