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
	"os/signal"
	"syscall"
	"time"

	"github.com/bbockelm/htcondor-iri/auth"
	"github.com/bbockelm/htcondor-iri/condor"
	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/iri"
	"github.com/bbockelm/htcondor-iri/issuer"
	"github.com/bbockelm/htcondor-iri/principal"
)

func runServe(args []string, _, stderr io.Writer) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	file := fs.String("config", "", "root HTCondor configuration file (default: $CONDOR_CONFIG)")
	listen := fs.String("listen", "", "listen address, overriding IRI_LISTEN")
	debug := fs.Bool("debug", false, "log at debug level")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	log := newLogger(stderr, *debug)

	cfg, err := loadConfig(*file)
	if err != nil {
		log.Error("configuration refused", "error", err)
		return 1
	}
	if cfg.LogFile != "" {
		f, err := openLogFile(cfg.LogFile)
		if err != nil {
			log.Error("cannot open IRI_LOG", "error", err)
			return 1
		}
		defer func() { _ = f.Close() }()
		log = newLogger(f, *debug)
	}
	for _, w := range cfg.Warnings {
		log.Warn("configuration", "warning", w)
	}
	if *listen != "" {
		cfg.Listen = *listen
	}

	auths, chain, err := buildAuthenticators(cfg, log)
	if err != nil {
		log.Error("authentication setup failed", "error", err)
		return 1
	}
	// Off-host, the SciTokens issuer is how the server acts as a user
	// toward the schedd, and its metadata and JWKS are served beside the
	// API for the schedd host to fetch. It exists before the schedd
	// connection, which presents its tokens.
	var iss *issuer.Issuer
	var remote condor.Credentials
	if cfg.Topology == config.TopologyRemote {
		var closeIssuer func()
		iss, closeIssuer, err = remoteIssuer(context.Background(), cfg, log)
		if err != nil {
			log.Error("SciTokens issuer setup failed", "error", err)
			return 1
		}
		defer closeIssuer()
		remote = iss
	}

	conn := newConditionalConn(cfg, remote)
	lim := buildLimits(cfg, log)
	lim.attach(conn)
	if conn.err != nil {
		log.Warn("no schedd connection", "error", conn.err)
	}
	account, err := buildAccount(cfg, conn, log)
	if err != nil {
		log.Error("account setup failed", "error", err)
		return 1
	}
	compute, err := buildCompute(cfg, conn, account, log)
	if err != nil {
		log.Error("compute setup failed", "error", err)
		return 1
	}
	tasks, err := buildTasks(cfg, conn, log)
	if err != nil {
		log.Error("filesystem task setup failed", "error", err)
		return 1
	}

	st := buildStatus(cfg, conn, log)
	web, err := buildWeb(cfg, chain, conn, st, log)
	if err != nil {
		log.Error("web interface setup failed", "error", err)
		return 1
	}
	if web != nil {
		// The pages call the API with session tokens.
		auths = append([]principal.Authenticator{web.SessionTokens()}, auths...)
	}

	deps := iri.Deps{
		Catalog:        cfg.Catalog(time.Now()),
		PublicURL:      cfg.PublicURL,
		TrustedProxies: cfg.TrustedProxies,
		Authenticators: auths,
		// An upload's body is bounded by the task backend's own limit.
		MaxRequestBytes: cfg.HTTP.MaxRequestBytes,
		MaxUploadBytes:  cfg.Tasks.UploadLimit,
		Status:          st,
		Account:         account,
		Storage:         buildStorage(cfg),
		Compute:         compute,
		Tasks:           tasks,
		Logger:          log,
	}
	handler := iri.New(deps)
	if web != nil {
		defer web.Close()
		handler = web.Mount(handler)
	}
	if iss != nil {
		handler = iss.Mount(handler)
	}
	handler = lim.wrap(handler, cfg, iss, log)

	// Everything that needs root has been read: the signing key (into
	// conn's minter), the web client secret, the TLS key pair and IRI_LOG
	// (opened). The
	// listener is bound now too, in case IRI_LISTEN is a privileged port.
	ln, tlsCfg, err := bindListener(cfg)
	if err != nil {
		log.Error("cannot listen", "error", err)
		return 1
	}
	if err := dropPrivileges(cfg, log); err != nil {
		_ = ln.Close()
		log.Error("cannot give up root", "error", err)
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	defer survivesHangup(log)()
	startBackground(ctx)
	go lim.report(ctx, log)
	if err := serve(ctx, cfg, ln, tlsCfg, handler, log); err != nil {
		log.Error("server failed", "error", err)
		return 1
	}
	return 0
}

// newLogger returns the server's logger writing to w, and makes the slog
// default (which the HTCondor client libraries log through) write there too.
func newLogger(w io.Writer, debug bool) *slog.Logger {
	level := slog.LevelInfo
	if debug {
		level = slog.LevelDebug
	}
	// The HTCondor client libraries log every connection at INFO through
	// slog's default logger; keep that to warnings unless debugging.
	libLevel := slog.LevelWarn
	if debug {
		libLevel = slog.LevelDebug
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: libLevel})))
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: level}))
}

// openLogFile opens path (IRI_LOG) for appending, creating it if needed.
// Appending keeps earlier runs' lines across condor_master restarts and
// lets logrotate's copytruncate work.
func openLogFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
}

// survivesHangup catches SIGHUP until the returned function is called.
// condor_master sends SIGHUP to the daemons it starts on every
// condor_reconfig, and its default action would end the server. It is
// caught rather than ignored: an ignored signal stays ignored in the
// commands the server runs.
func survivesHangup(log *slog.Logger) func() {
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-hup:
				log.Info("SIGHUP received (condor_reconfig); the configuration is read at start only: restart the server to apply changes")
			case <-done:
				return
			}
		}
	}()
	return func() {
		signal.Stop(hup)
		close(done)
	}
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

// serve serves on ln until ctx ends, then shuts down gracefully. With
// tlsCfg it serves HTTPS.
func serve(ctx context.Context, cfg *config.Config, ln net.Listener, tlsCfg *tls.Config, h http.Handler, log *slog.Logger) error {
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
	chain, err := auth.FromConfig(cfg.Param, auth.WithLogger(log))
	if errors.Is(err, auth.ErrNoProviders) {
		log.Warn("no authentication provider configured; secured operations answer 401")
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	log.Info("authentication providers", "providers", chain.Providers())
	return []principal.Authenticator{chain}, chain, nil
}
