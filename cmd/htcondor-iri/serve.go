package main

import (
	"context"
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
	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/iri"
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
	level := slog.LevelInfo
	if *debug {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: level}))
	// The HTCondor client libraries log every connection at INFO through
	// slog's default logger; keep that to warnings unless debugging.
	libLevel := slog.LevelWarn
	if *debug {
		libLevel = slog.LevelDebug
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: libLevel})))

	cfg, err := loadConfig(*file)
	if err != nil {
		log.Error("configuration refused", "error", err)
		return 1
	}
	for _, w := range cfg.Warnings {
		log.Warn("configuration", "warning", w)
	}
	if *listen != "" {
		cfg.Listen = *listen
	}

	auths, err := buildAuthenticators(cfg, log)
	if err != nil {
		log.Error("authentication setup failed", "error", err)
		return 1
	}

	conn := newConditionalConn(cfg)
	if conn.err != nil {
		log.Warn("no schedd connection", "error", conn.err)
	}
	account, err := buildAccount(cfg, conn, log)
	if err != nil {
		log.Error("account setup failed", "error", err)
		return 1
	}

	deps := iri.Deps{
		Catalog:        cfg.Catalog(time.Now()),
		PublicURL:      cfg.PublicURL,
		Authenticators: auths,
		Status:         buildStatus(cfg, conn, log),
		Account:        account,
		Storage:        buildStorage(cfg),
		Logger:         log,
	}

	if cfg.Backend == config.BackendCE {
		comp, err := buildCECompute(cfg, conn, log)
		if err != nil {
			log.Error("CE compute backend", "error", err)
			return 1
		}
		deps.Compute = comp
	}

	handler := iri.New(deps)
	if cfg.Topology == config.TopologyRemote {
		// Off-host: the SciTokens issuer is how the server acts as a
		// user toward the schedd, and its metadata and JWKS are served
		// beside the API for the schedd host to fetch.
		iss, closeIssuer, err := remoteIssuer(context.Background(), cfg, log)
		if err != nil {
			log.Error("SciTokens issuer setup failed", "error", err)
			return 1
		}
		defer closeIssuer()
		handler = iss.Mount(handler)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// condor_master sends SIGHUP to the daemons it starts on every
	// condor_reconfig, and its default action would end the server. It
	// is caught rather than ignored: an ignored signal stays ignored in
	// the commands the server runs.
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)
	go func() {
		for range hup {
			log.Info("SIGHUP received (condor_reconfig); the configuration is read at start only")
		}
	}()
	if err := serve(ctx, cfg, handler, log); err != nil {
		log.Error("server failed", "error", err)
		return 1
	}
	return 0
}

// serve listens on cfg.Listen until ctx ends, then shuts down gracefully.
func serve(ctx context.Context, cfg *config.Config, h http.Handler, log *slog.Logger) error {
	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return err
	}
	srv := &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 30 * time.Second,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}
	errc := make(chan error, 1)
	go func() {
		if cfg.TLSCertFile != "" {
			errc <- srv.ServeTLS(ln, cfg.TLSCertFile, cfg.TLSKeyFile)
		} else {
			errc <- srv.Serve(ln)
		}
	}()
	scheme := "http"
	if cfg.TLSCertFile != "" {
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
// authenticator. With no provider configured every secured operation
// answers 401.
func buildAuthenticators(cfg *config.Config, log *slog.Logger) ([]principal.Authenticator, error) {
	chain, err := auth.FromConfig(cfg.Param, auth.WithLogger(log))
	if errors.Is(err, auth.ErrNoProviders) {
		log.Warn("no authentication provider configured; secured operations answer 401")
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	log.Info("authentication providers", "providers", chain.Providers())
	return []principal.Authenticator{chain}, nil
}
