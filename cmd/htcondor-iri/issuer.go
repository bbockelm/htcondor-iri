package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/htcondor/golang-htcondor/audit"
	htcconfig "github.com/htcondor/golang-htcondor/config"

	"github.com/bbockelm/htcondor-iri/backend/cecompute"
	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/internal/daemoncmd"
	"github.com/bbockelm/htcondor-iri/internal/iriaudit"
	"github.com/bbockelm/htcondor-iri/internal/privdrop"
	"github.com/bbockelm/htcondor-iri/issuer"
	"github.com/bbockelm/htcondor-iri/store"
	"github.com/bbockelm/htcondor-iri/store/keystore"
)

// openKeystore opens the issuer keystore in IRI_STATE_DIR, sealed with the
// signing keys in this host's SEC_PASSWORD_DIRECTORY.
func openKeystore(ctx context.Context, cfg *config.Config) (*keystore.Store, error) {
	hc, ok := cfg.Params().(*htcconfig.Config)
	if !ok {
		return nil, errors.New("the configuration was not read from HTCondor configuration files")
	}
	keks, err := keystore.SigningKEKs(hc)
	if err != nil {
		return nil, err
	}
	return keystore.Open(ctx, filepath.Join(cfg.StateDir, keystore.FileName), keystore.Options{KEKs: keks})
}

func newIssuer(cfg *config.Config, keys issuer.Keys) (*issuer.Issuer, error) {
	return issuer.New(issuer.Options{
		URL:         cfg.Issuer.URL,
		Audience:    cfg.Issuer.Audience,
		ServiceUser: cfg.Issuer.ServiceUser,
		Keys:        keys,
		Algorithm:   cfg.Issuer.Algorithm,
		Standby:     cfg.Issuer.Standby,
		Lifetime:    cfg.Issuer.TokenLifetime,
	})
}

// remoteIssuer sets up the REMOTE topology's SciTokens issuer: it opens
// the keystore, generates a key for each configured algorithm that has
// none (calling generated, when set, for each), and returns the
// issuer (the condor.Credentials for this topology) and a function that
// closes the keystore.
func remoteIssuer(ctx context.Context, cfg *config.Config, log *slog.Logger, generated func(keystore.Key)) (*issuer.Issuer, func(), error) {
	hostKey, err := ensureHostSigningKey(ctx, cfg)
	if err != nil {
		return nil, nil, err
	}
	if hostKey != "" {
		log.Warn("generated this host's signing key, which seals the issuer's keys; back it up", "path", hostKey)
	}
	ks, err := openKeystore(ctx, cfg)
	if err != nil {
		return nil, nil, err
	}
	// The issuer checks the algorithms before any key is made for them.
	iss, err := newIssuer(cfg, ks)
	if err != nil {
		_ = ks.Close()
		return nil, nil, err
	}
	had, err := ks.Keys(ctx)
	if err != nil {
		_ = ks.Close()
		return nil, nil, err
	}
	created, err := ks.Ensure(ctx, cfg.Issuer.Algorithms())
	if err != nil {
		_ = ks.Close()
		return nil, nil, err
	}
	for _, k := range created {
		log.Info("generated a SciTokens issuer key", "algorithm", k.Algorithm, "kid", k.ID)
		if generated != nil {
			generated(k)
		}
		if k.Algorithm == cfg.Issuer.Algorithm && len(had) > 0 {
			log.Warn("the signing algorithm had no published key, so a new one signs at once: "+
				"a schedd refuses its tokens until it refetches the issuer's keys (up to 10 minutes). "+
				"List the next algorithm in IRI_ISSUER_STANDBY_ALGORITHMS ahead of a switch to avoid this",
				"algorithm", k.Algorithm)
		}
	}
	// The server re-reads the keystore to see rotations; once it has given
	// up root, the keystore must be the service account's.
	if privdrop.Applies(cfg.DropPrivileges) {
		id, err := privdrop.Lookup(ctx, cfg.ServiceUser)
		if err == nil {
			err = ks.Chown(id.UID, id.GID)
		}
		if err != nil {
			_ = ks.Close()
			return nil, nil, err
		}
	}
	if _, err := iss.JWKS(ctx); err != nil {
		_ = ks.Close()
		return nil, nil, err
	}
	if cfg.TLSCertFile == "" {
		log.Warn("the listener is plain HTTP: the schedd host fetches the issuer's keys over HTTPS, so a TLS proxy must serve " +
			cfg.Issuer.URL)
	}
	log.Info("SciTokens issuer", "issuer", iss.URL(), "audience", iss.Audience(), "jwks", iss.JWKSURL())
	return iss, func() { _ = ks.Close() }, nil
}

const issuerUsage = `usage: htcondor-iri issuer <command> [-config FILE] [flags]

The off-host (IRI_TOPOLOGY = REMOTE) SciTokens issuer.

  init            create the keystore and its first keys (serve also does this),
                  and this host's signing key if it has none; then print the
                  schedd host's configuration
  list            list the keys and their state (pending, active, retiring)
  rotate [-now]   add a key; it is published at once and starts signing after
                  IRI_ISSUER_KEY_LEAD (default 15 minutes), so every schedd has
                  fetched it first. -now signs with it at once: schedds that
                  cached the key set in the last 10 minutes refuse its tokens
                  until they refetch it
  jwks            print the published key set
  schedd-config   print what the schedd host's administrator adds;
                  -mapfile-line prints only the CERTIFICATE_MAPFILE line

With IRI_USER_CREDENTIALS = htcondor-api the server runs no issuer: only
schedd-config works, and it prints the access point's htcondordb table
owners and the service token's condor_token_create command.
`

func runIssuer(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "-help" || args[0] == "--help" || args[0] == "help" {
		fmt.Fprint(stderr, issuerUsage)
		if len(args) == 0 {
			return 2
		}
		return 0
	}
	sub := args[0]
	fs := flag.NewFlagSet("issuer "+sub, flag.ContinueOnError)
	fs.SetOutput(stderr)
	file := fs.String("config", "", "root HTCondor configuration file (default: $CONDOR_CONFIG)")
	now := fs.Bool("now", false, "rotate: sign with the new key immediately")
	alg := fs.String("algorithm", "", "rotate: only this configured algorithm (default: every configured algorithm)")
	mapLine := fs.Bool("mapfile-line", false, "schedd-config: print only the CERTIFICATE_MAPFILE line")
	switch sub {
	case "init", "list", "rotate", "jwks", "schedd-config":
	default:
		fmt.Fprintf(stderr, "htcondor-iri issuer: unknown command %q\n\n%s", sub, issuerUsage)
		return 2
	}
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	fail := func(err error) int {
		fmt.Fprintf(stderr, "htcondor-iri issuer %s: %v\n", sub, err)
		return 1
	}
	cfg, err := loadConfig(*file)
	if err != nil {
		return fail(err)
	}
	if cfg.Topology != config.TopologyRemote {
		return fail(fmt.Errorf("IRI_TOPOLOGY is %s: the SciTokens issuer exists only in the REMOTE topology", cfg.Topology))
	}
	if cfg.GrantsFromHTCondorAPI() {
		if sub != "schedd-config" {
			return fail(errors.New("IRI_USER_CREDENTIALS = htcondor-api: the server runs no SciTokens issuer"))
		}
		if *mapLine {
			fmt.Fprintln(stderr, "# IRI_USER_CREDENTIALS = htcondor-api: the schedd needs no CERTIFICATE_MAPFILE line")
			return 0
		}
		printGrantModeConfig(stdout, cfg)
		return 0
	}
	if sub == "schedd-config" {
		printScheddConfig(stdout, cfg, *mapLine)
		return 0
	}

	ctx := context.Background()
	if sub == "init" {
		hostKey, err := ensureHostSigningKey(ctx, cfg)
		if err != nil {
			return fail(err)
		}
		if hostKey != "" {
			fmt.Fprintf(stdout, "# generated this host's signing key %s; back it up\n", hostKey)
		}
	}
	ks, err := openKeystore(ctx, cfg)
	if err != nil {
		return fail(err)
	}
	defer func() { _ = ks.Close() }()

	switch sub {
	case "init":
		created, err := ks.Ensure(ctx, cfg.Issuer.Algorithms())
		if err != nil {
			return fail(err)
		}
		for _, k := range created {
			fmt.Fprintf(stdout, "# generated a %s key in %s\n", k.Algorithm, filepath.Join(cfg.StateDir, keystore.FileName))
			report(stderr, cfg, keyEvent("init", k))
		}
		if len(created) == 0 {
			fmt.Fprintf(stdout, "# the keystore in %s already holds keys for %s\n", filepath.Join(cfg.StateDir, keystore.FileName),
				strings.Join(cfg.Issuer.Algorithms(), ", "))
		}
		printScheddConfig(stdout, cfg, false)
	case "list":
		keys, err := ks.Keys(ctx)
		if err != nil {
			return fail(err)
		}
		wraps, err := ks.Wrappings(ctx)
		if err != nil {
			return fail(err)
		}
		printKeys(stdout, cfg, keys, wraps, time.Now())
	case "rotate":
		lead := cfg.Issuer.KeyLead
		if *now {
			lead = 0
		}
		algs := cfg.Issuer.Algorithms()
		if *alg != "" {
			a, ok := keystore.CanonicalAlgorithm(*alg)
			if !ok || !slices.Contains(algs, a) {
				return fail(fmt.Errorf("-algorithm %q is not one of the configured algorithms (%s)", *alg, strings.Join(algs, ", ")))
			}
			algs = []string{a}
		}
		for _, a := range algs {
			k, err := ks.Rotate(ctx, a, lead, cfg.Issuer.KeyRetain())
			if err != nil {
				report(stderr, cfg, daemoncmd.Event{Type: iriaudit.IssuerKey, Outcome: audit.OutcomeFailure, Reason: "rotate_failed",
					Details: map[string]any{"Action": "rotated", "Algorithm": a}})
				return fail(err)
			}
			report(stderr, cfg, keyEvent("rotated", k))
			fmt.Fprintf(stdout, "added %s key %s; it may sign from %s\n", k.Algorithm, k.ID, k.ActiveFrom.UTC().Format(time.RFC3339))
		}
	case "jwks":
		keys, err := ks.Keys(ctx)
		if err != nil {
			return fail(err)
		}
		set, err := issuer.PublicSet(keys, time.Now(), cfg.Issuer.Algorithms())
		if err != nil {
			return fail(err)
		}
		b, err := json.MarshalIndent(set, "", "  ")
		if err != nil {
			return fail(err)
		}
		fmt.Fprintln(stdout, string(b))
	}
	return 0
}

// keyEvent reports a key the issuer command made.
func keyEvent(action string, k keystore.Key) daemoncmd.Event {
	return daemoncmd.Event{Type: iriaudit.IssuerKey, Subject: k.ID, Details: map[string]any{
		"Action": action, "Algorithm": k.Algorithm, "SignsFrom": k.ActiveFrom.Unix(),
	}}
}

func printKeys(w io.Writer, cfg *config.Config, keys []keystore.Key, wraps []string, now time.Time) {
	fmt.Fprintf(w, "issuer:    %s\n", cfg.Issuer.URL)
	fmt.Fprintf(w, "audience:  %s\n", cfg.Issuer.Audience)
	fmt.Fprintf(w, "signs:     %s\n", cfg.Issuer.Algorithm)
	fmt.Fprintf(w, "standby:   %s\n", strings.Join(cfg.Issuer.Standby, ", "))
	fmt.Fprintf(w, "sealed by: %s\n\n", strings.Join(wraps, ", "))
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "KID\tALG\tSTATE\tSIGNS FROM\tRETIRES")
	signing, _ := issuer.SigningKey(keys, now, cfg.Issuer.Algorithm)
	algs := cfg.Issuer.Algorithms()
	for _, k := range keys {
		state := k.State(now)
		switch {
		case !slices.Contains(algs, k.Algorithm):
			state = "unpublished (algorithm not configured)"
		case k.ID == signing.ID:
			state += " (signing)"
		case k.Algorithm != cfg.Issuer.Algorithm && k.Published(now):
			state = "standby"
		}
		retire := "-"
		if !k.RetireAt.IsZero() {
			retire = k.RetireAt.UTC().Format(time.RFC3339)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", k.ID, k.Algorithm, state, k.ActiveFrom.UTC().Format(time.RFC3339), retire)
	}
	_ = tw.Flush()
}

// ceStartLocalUniverse is the START_LOCAL_UNIVERSE expression an
// HTCondor-CE needs in front of an off-host server: it admits the server's
// filesystem task jobs and route-check jobs, each running exe with fixed
// arguments, and nothing else.
func ceStartLocalUniverse(exe string) string {
	return fmt.Sprintf(`START_LOCAL_UNIVERSE = TARGET.Cmd =?= %q && TARGET.TransferExecutable =?= false && TARGET.Arguments =?= undefined && `+
		`((TARGET.IriTask =?= true && regexp("^fsop [a-z]+$", TARGET.Args ?: "")) || `+
		`(TARGET.%s =?= true && regexp("^%s (match|route)$", TARGET.Args ?: "")))`,
		exe, cecompute.AttrRouteCheck, cecompute.RouteCommandName)
}

func printScheddConfig(w io.Writer, cfg *config.Config, mapfileOnly bool) {
	if cfg.Backend == config.BackendCE {
		printCEConfig(w, cfg, mapfileOnly)
		return
	}
	line := issuer.MapfileLine(cfg.Issuer.URL)
	if mapfileOnly {
		fmt.Fprintln(w, line)
		return
	}
	host := cfg.ScheddName
	if host == "" {
		host = cfg.ScheddAddress
	}
	fmt.Fprintf(w, `# The schedd host (%s) trusts this server's SciTokens issuer with
# the configuration below. Apply it there, then run condor_reconfig.
# Removing the mapfile line revokes the server.
#
# 1. HTCondor configuration (e.g. /etc/condor/config.d/60-htcondor-iri.conf).
#    Skip CERTIFICATE_MAPFILE if it is already set (an HTCondor-CE sets it);
#    put the line from step 2 in that file instead.
CERTIFICATE_MAPFILE = /etc/condor/condor_mapfile
`, host)
	if cfg.Issuer.Audience != issuer.AnyAudience {
		fmt.Fprintf(w, "SCITOKENS_SERVER_AUDIENCE = $(SCITOKENS_SERVER_AUDIENCE) %s\n", cfg.Issuer.Audience)
	}
	fmt.Fprint(w, tableOwners(cfg))
	fmt.Fprintf(w, `#
# 2. The CERTIFICATE_MAPFILE line: tokens from this issuer map to the
#    local account their subject names. The name field is a regular
#    expression written without delimiters; if the schedd sets
#    CERTIFICATE_MAPFILE_ASSUME_HASH_KEYS = true, use this form instead:
#    %s
%s
#
# 3. The schedd accepts SCITOKENS for READ and WRITE (the default with
#    "use security:recommended") and presents a host certificate
#    (AUTH_SSL_SERVER_CERTFILE, AUTH_SSL_SERVER_KEYFILE) that this server
#    trusts through AUTH_SSL_CLIENT_CAFILE or the system trust store.
#
# 4. The schedd host's system trust store trusts this server's HTTPS
#    certificate: its SciTokens library fetches, over HTTPS only,
#      %s/.well-known/openid-configuration
#      %s/jwks
`, issuer.MapfileLineHashKeys(cfg.Issuer.URL), line, cfg.Issuer.URL, cfg.Issuer.URL)
}

// printGrantModeConfig is printScheddConfig with IRI_USER_CREDENTIALS =
// htcondor-api: the server's identity owns htcondordb's iri_* tables, and
// its service token is an IDTOKEN the access point issues.
func printGrantModeConfig(w io.Writer, cfg *config.Config) {
	host := cfg.ScheddName
	if host == "" {
		host = cfg.ScheddAddress
	}
	user := cfg.Issuer.ServiceUser
	fmt.Fprintf(w, `# The access point (%[1]s) needs no CERTIFICATE_MAPFILE line and no
# SCITOKENS settings for this server: users' grants from htcondor-api
# carry IDTOKENs, and the server's own token is one the access point
# issues.
#
# 1. The owners of htcondordb's iri_* tables. %[2]s
`, host, grantModeOwners(cfg))
	fmt.Fprint(w, tableOwners(cfg))
	fmt.Fprintf(w, `#
# 2. The server's token, created on the access point and saved where this
#    server reads it (SEC_TOKEN_DIRECTORY, else SEC_TOKEN_SYSTEM_DIRECTORY):
#      condor_token_create -identity %[1]s@<UID_DOMAIN> -authz READ -authz WRITE > %[1]s.token
#
# 3. The schedd and htcondordb accept IDTOKENS for READ and WRITE (the
#    default with "use security:recommended").
`, user)
}

// grantModeOwners says what step 1 of printGrantModeConfig needs.
func grantModeOwners(cfg *config.Config) string {
	if tableOwners(cfg) == "" {
		return "The package's 60-htcondor-iri.conf\n#    gives them to " + cfg.Issuer.ServiceUser + "@$(UID_DOMAIN): nothing to add."
	}
	return "Put these lines in a file that sorts after\n#    the package's 60-htcondor-iri.conf (e.g. /etc/condor/config.d/61-htcondor-iri-offhost.conf),\n#    then run condor_reconfig."
}

// printCEConfig is printScheddConfig for an HTCondor-CE, whose mapfile
// regular expressions are written between slashes
// (CERTIFICATE_MAPFILE_ASSUME_HASH_KEYS) and whose htcondordb and local
// universe accept nothing from the server by default.
func printCEConfig(w io.Writer, cfg *config.Config, mapfileOnly bool) {
	line := issuer.MapfileLineHashKeys(cfg.Issuer.URL)
	if mapfileOnly {
		fmt.Fprintln(w, line)
		return
	}
	host := cfg.ScheddName
	if host == "" {
		host = cfg.ScheddAddress
	}
	fmt.Fprintf(w, `# The HTCondor-CE (%s) trusts this server's SciTokens issuer with the
# configuration below. Apply it there, then run condor_ce_reconfig and
# restart htcondordb, which reads its security settings only at start.
# Removing the mapfile line revokes the server.
#
# 1. HTCondor-CE configuration (e.g. /etc/condor-ce/config.d/62-htcondor-iri-offhost.conf;
#    the package installs it commented out).
`, host)
	if cfg.Issuer.Audience != issuer.AnyAudience {
		fmt.Fprintf(w, "SCITOKENS_SERVER_AUDIENCE = $(SCITOKENS_SERVER_AUDIENCE) %s\n", cfg.Issuer.Audience)
	}
	fmt.Fprintf(w, `HTCONDORDB.SEC_DEFAULT_AUTHENTICATION_METHODS = $(SEC_DEFAULT_AUTHENTICATION_METHODS), SCITOKENS
%[1]s%[2]s
# Optional: job states reach htcondordb within 1 second rather than 5, at
# the cost of more frequent writes by the schedd.
#SCHEDD_JOB_QUEUE_LOG_FLUSH_DELAY = 1
#
# 2. The mapfile line, in a file of its own in /etc/condor-ce/mapfiles.d/
#    (e.g. 50-htcondor-iri.conf): tokens from this issuer map to the CE
#    account their subject names.
%[3]s
#
# 3. The CE's host certificate (AUTH_SSL_SERVER_CERTFILE) is one this server
#    trusts through AUTH_SSL_CLIENT_CAFILE or AUTH_SSL_CLIENT_CADIR.
#
# 4. The CE's system trust store trusts this server's HTTPS certificate: its
#    SciTokens library and htcondordb fetch, over HTTPS only,
#      %[4]s/.well-known/openid-configuration
#      %[4]s/jwks
#
# 5. %[5]s is installed on the CE: task and route-check jobs
#    run it there as the user.
`, tableOwners(cfg), ceStartLocalUniverse(cfg.Tasks.Executable), line, cfg.Issuer.URL, cfg.Tasks.Executable)
}

// ownedTables are htcondordb's tables only the server's identity writes.
var ownedTables = store.OwnedTables

// packagedServiceUsers are the accounts the package's 60-htcondor-iri.conf
// gives htcondordb's iri_* tables to: the co-located server's, condor, and
// the off-host server's, htcondor-iri.
var packagedServiceUsers = []string{"condor", "htcondor-iri"}

// tableOwners is the configuration that gives htcondordb's iri_* tables to
// the server's identity when it is not one the package's
// 60-htcondor-iri.conf names, and nothing when it is.
func tableOwners(cfg *config.Config) string {
	if slices.Contains(packagedServiceUsers, cfg.Issuer.ServiceUser) {
		return ""
	}
	var b strings.Builder
	for _, t := range ownedTables {
		fmt.Fprintf(&b, "%s = %s@$(UID_DOMAIN)\n", store.OwnerKnob(t), cfg.Issuer.ServiceUser)
	}
	return b.String()
}
