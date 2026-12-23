package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/htcondor/cedar/security"
	"github.com/htcondor/golang-htcondor/audit"
	htcconfig "github.com/htcondor/golang-htcondor/config"
	"github.com/htcondor/golang-htcondor/daemon"
	"github.com/htcondor/golang-htcondor/logging"

	"github.com/bbockelm/htcondor-iri/auth"
	"github.com/bbockelm/htcondor-iri/condor"
	"github.com/bbockelm/htcondor-iri/grant"
	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/internal/iriaudit"
	"github.com/bbockelm/htcondor-iri/internal/metrics"
	"github.com/bbockelm/htcondor-iri/internal/privdrop"
	"github.com/bbockelm/htcondor-iri/internal/safefs"
	"github.com/bbockelm/htcondor-iri/issuer"
	"github.com/bbockelm/htcondor-iri/principal"
	"github.com/bbockelm/htcondor-iri/store/keystore"
)

// Subsys is the server's HTCondor subsystem: it names IRI_LOG, IRI_DEBUG,
// MAX_IRI_LOG, IRI_AUDIT_LOG, IRI_ADDRESS_FILE and the daemon ad.
const Subsys = "IRI"

// serveFlags are serve's command line.
type serveFlags struct {
	file, listen, localName string
	debug                   bool
}

func parseServeFlags(args []string, stderr io.Writer) (serveFlags, error) {
	var f serveFlags
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&f.file, "config", "", "root HTCondor configuration file (default: $CONDOR_CONFIG)")
	fs.StringVar(&f.listen, "listen", "", "listen address, overriding IRI_LISTEN")
	fs.BoolVar(&f.debug, "debug", false, "log every destination at debug level")
	// condor_master passes these to a daemon in DC_DAEMON_LIST.
	fs.StringVar(&f.localName, "local-name", "", "HTCondor local name (passed by condor_master)")
	_ = fs.String("sock", "", "shared-port endpoint name (passed by condor_master; the socket itself is inherited)")
	_ = fs.Bool("f", false, "run in the foreground (always)")
	_ = fs.Bool("t", false, "log to standard error (ignored; IRI_LOG decides)")
	err := fs.Parse(args)
	return f, err
}

func runServe(args []string, _, stderr io.Writer) int {
	f, err := parseServeFlags(args, stderr)
	if err != nil {
		return 2
	}
	scrubInheritedSecrets()
	level := slog.LevelInfo
	if f.debug {
		level = slog.LevelDebug
	}
	log, early := newEarlyLog(stderr, level)
	// Until the daemon log exists, the client libraries log here too, at
	// warnings and above.
	slog.SetDefault(slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: max(level, slog.LevelWarn)})))

	hc, err := htcconfig.NewWithOptions(htcconfig.ConfigOptions{Subsystem: Subsys, LocalName: f.localName, ConfigFile: f.file})
	if err != nil {
		log.Error("cannot read the HTCondor configuration", "error", err)
		return 1
	}
	cfg, err := config.FromParams(hc)
	if err != nil {
		log.Error("configuration refused", "error", err)
		return 1
	}
	if f.listen != "" {
		cfg.Listen = f.listen
	}
	for _, w := range cfg.Warnings {
		log.Warn("configuration", "warning", w)
	}
	rec := iriaudit.New()
	ctx := context.Background()
	m := metrics.New(metrics.BuildInfo{Version: version, Backend: string(cfg.Backend), Topology: string(cfg.Topology)})
	m.SetResources(resourceIDs(cfg))

	// As root: everything that needs it, then give it up for good.
	rp, err := rootPhase(ctx, cfg, hc, rec, m, log)
	if err != nil {
		log.Error("startup failed", "error", err)
		return 1
	}
	defer rp.close()

	// The daemon: its log (IRI_LOG, rotated at MAX_IRI_LOG, levels from
	// IRI_DEBUG), its audit journal (IRI_AUDIT_LOG), and condor_master's
	// readiness and keepalive. Built after the drop so its files belong to
	// the account the server runs as.
	opts := daemon.Options{Subsys: Subsys, LocalName: f.localName, Config: hc}
	if cfg.LogFile != "" {
		// The log the configuration resolved, its default included; the
		// daemon package's own default is $(LOG)/IriLog.
		hc.Set(Subsys+"_LOG", cfg.LogFile)
	}
	if cfg.LogFile == "" {
		// No IRI_LOG: standard error, as before.
		opts.Logger, err = logging.New(&logging.Config{
			OutputPath: "stderr", DestinationLevels: logging.ParseDestinationLevels(Subsys, hc),
			DefaultLevel: logging.DefaultDaemonLevel, SkipGlobalInstall: true,
		})
		if err != nil {
			log.Error("cannot build the log", "error", err)
			return 1
		}
	}
	switch {
	case rp.drop:
		// The daemon package makes the service account the effective one,
		// root kept as the saved uid.
		hc.Set("CONDOR_IDS", fmt.Sprintf("%d.%d", rp.id.UID, rp.id.GID))
		hc.Set("DROP_PRIVILEGES", "true")
	case os.Geteuid() == 0:
		// IRI_DROP_PRIVILEGES = false, or not Linux: stay root.
		hc.Set("DROP_PRIVILEGES", "false")
	}
	d, err := daemon.New(opts)
	if err != nil {
		log.Error("daemon setup failed", "error", err)
		return 1
	}
	if rp.drop {
		// A switch that did not happen as it should is fatal.
		if err := privdrop.Check(rp.id); err != nil {
			log.Error("switching to the service account failed", "error", err)
			return 1
		}
		log.Info("running as the service account, with root saved", "user", rp.id.Name, "uid", rp.id.UID, "gid", rp.id.GID)
		rec.PrivilegesDropped(ctx, rp.id.Name, rp.id.UID, rp.id.GID)
	}
	applyLogLevels(d, hc, f.debug)
	d.OnReconfig(func(c *htcconfig.Config) { applyLogLevels(d, c, f.debug) })
	dlog := d.Logger().Slog(logging.DestinationGeneral)
	if cfg.LogFile != "" {
		early.replay(dlog.Handler())
	}
	// The client libraries log through slog's default logger, at INFO for
	// every connection: their records go to the schedd destination, which
	// IRI_DEBUG sets (warnings by default).
	slog.SetDefault(d.Logger().Slog(logging.DestinationSchedd))
	rec.Attach(journalOf(d))

	err = runDaemon(ctx, d, cfg, rp, rec, dlog, f.listen)
	if err != nil {
		dlog.Error("server failed", "error", err)
		return 1
	}
	return 0
}

// inheritedSecrets are the environment variables condor_master passes
// session keys in.
var inheritedSecrets = []string{security.EnvCondorPrivateInherit, "_" + security.EnvCondorPrivateInherit}

// scrubInheritedSecrets imports the sessions condor_master passed and
// removes them from the environment, so no process the server starts
// (sacctmgr, the CE's route check) receives them.
func scrubInheritedSecrets() {
	_, _ = security.ImportInheritedSessions()
	for _, name := range inheritedSecrets {
		_ = os.Unsetenv(name)
	}
}

// journalOf is the daemon's audit journal as an AppRecorder, nil when it
// keeps none.
func journalOf(d *daemon.Daemon) audit.AppRecorder {
	if j := d.Audit(); j != nil {
		return j
	}
	return nil
}

// applyLogLevels sets the log levels from IRI_DEBUG, with the schedd
// destination (the client libraries' per-connection chatter) at warnings
// unless IRI_DEBUG names it; -debug puts everything at debug.
func applyLogLevels(d *daemon.Daemon, c *htcconfig.Config, debug bool) {
	levels := logging.ParseDestinationLevels(Subsys, c)
	if _, set := levels[logging.DestinationSchedd]; !set {
		levels[logging.DestinationSchedd] = logging.VerbosityWarn
	}
	def := logging.DefaultDaemonLevel
	if debug {
		for k := range levels {
			levels[k] = logging.VerbosityDebug
		}
		def = logging.VerbosityDebug
	}
	d.Logger().ApplyLevels(levels, def)
}

// rootParts is what the server reads and binds before it gives up root.
type rootParts struct {
	conn *conditionalConn
	iss  *issuer.Issuer
	// grants are the users' htcondor-api grants (IRI_USER_CREDENTIALS =
	// htcondor-api); nil otherwise.
	grants *grant.Credentials
	httpLn net.Listener
	tlsCfg *tls.Config
	cmdLn  net.Listener // the command socket's own bind, outside condor_master
	// webSecret is IRI_WEB_CLIENT_SECRET_FILE's content, read as root.
	webSecret string
	// linkSecrets are the IRI_AUTH_<p>_LINK_CLIENT_SECRET_FILE contents,
	// read as root.
	linkSecrets map[string]string
	// m is the server's metrics; metricsToken is IRI_METRICS_TOKEN_FILE's
	// content, read as root; metricsLn is IRI_METRICS_LISTEN's listener.
	m            *metrics.Metrics
	metricsToken string
	metricsLn    net.Listener
	// id is the account the server runs as when drop (started as root).
	id      privdrop.Identity
	drop    bool
	closeFn []func()
}

func (rp *rootParts) close() {
	for i := len(rp.closeFn) - 1; i >= 0; i-- {
		rp.closeFn[i]()
	}
}

// rootPhase does, in order, everything that needs root before the server
// switches to its account: checks the directories of the files it writes
// as that account, reads (and extends) ids.json, sets up the off-host issuer, reads the signing key
// (into the schedd connection's minter), reads the web client secret and
// hands over the web session files, reads the TLS key pair, binds
// IRI_LISTEN (which may be a privileged port) and, outside condor_master,
// the command socket. The daemon package then makes the account the
// effective one, with root saved, as HTCondor's daemons run.
func rootPhase(ctx context.Context, cfg *config.Config, hc *htcconfig.Config, rec *iriaudit.Recorder, m *metrics.Metrics, log *slog.Logger) (*rootParts, error) {
	rp := &rootParts{m: m}
	id, drop, err := dropTarget(ctx, cfg)
	if err != nil {
		return nil, err
	}
	// The files the server writes as its account are in directories that
	// account can use.
	owner := safefs.Process()
	if drop {
		owner = safefs.Owner{UID: id.UID, GID: id.GID, Chown: true}
	}
	if err := prepareFiles(cfg, hc, owner, log); err != nil {
		return nil, err
	}
	rp.id, rp.drop = id, drop
	if drop {
		// Helper programs (sacctmgr, sshare, the CE's route check) run
		// wholly as the account, not with root as their real uid.
		if err := privdrop.SetChildAccount(id); err != nil {
			return nil, err
		}
	}
	// The ids the server publishes, kept in IRI_STATE_DIR.
	if err := resolveIDs(cfg, owner); err != nil {
		return nil, err
	}
	logIDs(cfg, log)

	// Off-host, the SciTokens issuer is how the server acts as a user
	// toward the schedd, and its metadata and JWKS are served beside the
	// API for the schedd host to fetch. It exists before the schedd
	// connection, which presents its tokens. With IRI_USER_CREDENTIALS =
	// htcondor-api the users' grants take its place, and the server's own
	// IDTOKEN comes from the token directory.
	var remote condor.Credentials
	var grantSealer grant.Sealer
	if cfg.GrantsFromHTCondorAPI() {
		g, sealer, err := remoteGrants(ctx, cfg, log)
		if err != nil {
			return nil, fmt.Errorf("htcondor-api grants setup: %w", err)
		}
		rp.grants, grantSealer = g, sealer
		remote = rec.CredentialsOf(g, iriaudit.KindHTCondorAPIIDToken, grantIssuer(cfg))
	} else if cfg.Topology == config.TopologyRemote {
		iss, closeIssuer, err := remoteIssuer(ctx, cfg, log, func(k keystore.Key) {
			rec.KeyGenerated(ctx, "server", "generated", k.ID, k.Algorithm, k.ActiveFrom)
		})
		if err != nil {
			return nil, fmt.Errorf("SciTokens issuer setup: %w", err)
		}
		rp.closeFn = append(rp.closeFn, closeIssuer)
		rp.iss = iss
		remote = rec.Credentials(iss, iss.URL())
	}
	rp.conn = newConditionalConnWith(cfg, remote, m)
	if rp.conn.err != nil {
		log.Warn("no schedd connection", "error", rp.conn.err)
	}
	if rp.grants != nil {
		db, err := grantDB(cfg, rp.conn)
		if err != nil {
			rp.close()
			return nil, err
		}
		rp.grants.SetStore(grant.NewStore(db, grantSealer))
	}
	// The web interface's client secret, and its session file, which the
	// server keeps writing after the drop.
	if rp.webSecret, err = webSecret(cfg); err != nil {
		rp.close()
		return nil, err
	}
	if rp.linkSecrets, err = readLinkSecrets(cfg); err != nil {
		rp.close()
		return nil, err
	}
	if drop {
		if err := prepareWebSessions(cfg, id); err != nil {
			rp.close()
			return nil, err
		}
	}

	if rp.metricsToken, err = metricsToken(cfg); err != nil {
		rp.close()
		return nil, err
	}

	rp.httpLn, rp.tlsCfg, err = bindListener(cfg)
	if err != nil {
		rp.close()
		return nil, fmt.Errorf("cannot listen: %w", err)
	}
	rp.closeFn = append(rp.closeFn, func() { _ = rp.httpLn.Close() })
	if cfg.Metrics.Listen != "" {
		if rp.metricsLn, err = net.Listen("tcp", cfg.Metrics.Listen); err != nil {
			rp.close()
			return nil, fmt.Errorf("IRI_METRICS_LISTEN: %w", err)
		}
		rp.closeFn = append(rp.closeFn, func() { _ = rp.metricsLn.Close() })
	}
	if !daemon.UnderCondorMaster() {
		// condor_master hands its daemons their command socket; anywhere
		// else it is bound here, in case IRI_COMMAND_LISTEN is privileged.
		// It is used only if no shared port server takes the daemon.
		rp.cmdLn, err = net.Listen("tcp", cfg.CommandListen)
		if err != nil {
			rp.close()
			return nil, fmt.Errorf("IRI_COMMAND_LISTEN: %w", err)
		}
	}

	// Started without root but with CAP_NET_BIND_SERVICE (the systemd
	// unit): the listeners are bound, so the capability goes, and the
	// commands the server runs do not inherit it.
	if released, err := privdrop.ReleaseBindCapability(); err != nil {
		if !errors.Is(err, syscall.ENOTSUP) {
			rp.close()
			return nil, fmt.Errorf("cannot give up CAP_NET_BIND_SERVICE: %w", err)
		}
		log.Warn("CAP_NET_BIND_SERVICE kept: this build cannot change the capabilities of every thread", "error", err)
	} else if released {
		log.Info("gave up CAP_NET_BIND_SERVICE after binding the listeners")
	}

	if !drop && os.Geteuid() == 0 {
		log.Warn("running as root: IRI_DROP_PRIVILEGES is false or this is not Linux")
	}
	return rp, nil
}

// addressFile is IRI_ADDRESS_FILE, by default $(LOG)/.iri_address; ""
// without LOG.
func addressFile(p interface{ Get(string) (string, bool) }) string {
	if v, ok := p.Get(Subsys + "_ADDRESS_FILE"); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	if logDir, ok := p.Get("LOG"); ok && strings.TrimSpace(logDir) != "" {
		return filepath.Join(strings.TrimSpace(logDir), ".iri_address")
	}
	return ""
}

// prepareFiles makes the directories of IRI_LOG, IRI_AUDIT_LOG and
// IRI_ADDRESS_FILE usable by o, the account the server runs as, or
// refuses them: a directory set in the configuration that o cannot use
// stops the server; the audit journal's and address file's by default
// only lose them, with a warning.
func prepareFiles(cfg *config.Config, hc *htcconfig.Config, o safefs.Owner, log *slog.Logger) error {
	if cfg.LogFile != "" {
		if err := prepareDir("IRI_LOG", filepath.Dir(cfg.LogFile), o); err != nil {
			return err
		}
	}
	optional := func(knob, path string) error {
		err := prepareDir(knob, filepath.Dir(path), o)
		if _, set := hc.Get(knob); err == nil || set {
			return err
		}
		log.Warn("the default file's directory is not usable", "knob", knob, "error", err)
		return nil
	}
	if ao, err := audit.OptionsFromConfig(hc, Subsys); err == nil && ao.Path != "" {
		if err := optional(Subsys+"_AUDIT_LOG", ao.Path); err != nil {
			return err
		}
	}
	if p := addressFile(hc); p != "" {
		if err := optional(Subsys+"_ADDRESS_FILE", p); err != nil {
			return err
		}
	}
	return nil
}

// bindListener binds cfg.Listen and loads the TLS key pair, if any, so that
// neither is read after the server gives up root.
func bindListener(cfg *config.Config) (net.Listener, *tls.Config, error) {
	if err := cfg.TLSError(); err != nil {
		return nil, nil, err
	}
	var tlsCfg *tls.Config
	if cfg.TLSCertFile != "" {
		cert, err := tls.LoadX509KeyPair(cfg.TLSCertFile, cfg.TLSKeyFile)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", cfg.TLSSource, err)
		}
		tlsCfg = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	}
	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return nil, nil, err
	}
	return ln, tlsCfg, nil
}

// serveHTTP serves h on ln until ctx ends, then shuts down gracefully.
// With tlsCfg it serves HTTPS.
func serveHTTP(ctx context.Context, cfg *config.Config, ln net.Listener, tlsCfg *tls.Config, h http.Handler, log *slog.Logger) error {
	srv := &http.Server{
		Handler:           h,
		ReadHeaderTimeout: config.ReadHeaderTimeout,
		ReadTimeout:       cfg.HTTP.ReadTimeout,
		WriteTimeout:      cfg.HTTP.WriteTimeout,
		IdleTimeout:       cfg.HTTP.IdleTimeout,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
		TLSConfig:         tlsCfg,
	}
	errc := make(chan error, 1)
	go func() {
		if tlsCfg != nil {
			errc <- srv.ServeTLS(ln, "", "")
		} else {
			errc <- srv.Serve(ln)
		}
	}()
	scheme := "http"
	if tlsCfg != nil {
		scheme = "https"
	}
	log.Info("listening", "address", ln.Addr().String(), "scheme", scheme, "version", version)

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	if err := <-errc; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// buildAuthenticators turns IRI_AUTH_PROVIDERS into one chained
// authenticator, returned also as the chain itself. With no provider
// configured every secured operation answers 401.
func buildAuthenticators(cfg *config.Config, log *slog.Logger) ([]principal.Authenticator, *auth.Chain, error) {
	chain, err := buildChain(cfg.Param, log)
	if chain == nil || err != nil {
		return nil, nil, err
	}
	return []principal.Authenticator{chain}, chain, nil
}

// buildChain is buildAuthenticators' chain, read through lookup; nil when
// no provider is configured.
func buildChain(lookup auth.Lookup, log *slog.Logger, opts ...auth.Option) (*auth.Chain, error) {
	chain, err := auth.FromConfig(lookup, append([]auth.Option{auth.WithLogger(log)}, opts...)...)
	if errors.Is(err, auth.ErrNoProviders) {
		log.Warn("no authentication provider configured; secured operations answer 401")
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	log.Info("authentication providers", "providers", chain.Providers())
	return chain, nil
}
