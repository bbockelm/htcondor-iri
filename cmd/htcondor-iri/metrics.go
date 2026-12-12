package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	htcacct "github.com/bbockelm/htcondor-iri/account/htcondor"
	"github.com/bbockelm/htcondor-iri/api"
	"github.com/bbockelm/htcondor-iri/backend/status"
	"github.com/bbockelm/htcondor-iri/internal/admin"
	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/internal/metrics"
	"github.com/bbockelm/htcondor-iri/principal"
	"github.com/bbockelm/htcondor-iri/store"
)

// metricsToken reads IRI_METRICS_TOKEN_FILE, "" when it is not set. It
// runs before the server gives up root.
func metricsToken(cfg *config.Config) (string, error) {
	if cfg.Metrics.TokenFile == "" {
		return "", nil
	}
	b, err := os.ReadFile(cfg.Metrics.TokenFile)
	if err != nil {
		return "", fmt.Errorf("IRI_METRICS_TOKEN_FILE: %w", err)
	}
	tok := strings.TrimSpace(string(b))
	if len(tok) < 16 {
		return "", errors.New("IRI_METRICS_TOKEN_FILE must hold a token of at least 16 characters")
	}
	return tok, nil
}

// resourceIDs are the configured resources' ids, the values the
// metrics' resource label takes.
func resourceIDs(cfg *config.Config) []string {
	var ids []string
	for _, c := range cfg.Compute {
		ids = append(ids, c.ID)
	}
	for _, f := range cfg.Filesystems {
		ids = append(ids, f.ID)
	}
	return ids
}

// metricsInstance is IRI_METRICS_INSTANCE, by default the host's name and
// the port of IRI_LISTEN.
func metricsInstance(cfg *config.Config) string {
	if cfg.Metrics.Instance != "" {
		return cfg.Metrics.Instance
	}
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "localhost"
	}
	if _, port, err := net.SplitHostPort(cfg.Listen); err == nil && port != "" {
		return host + ":" + port
	}
	return host
}

// newPersister returns the persister of the counters: in htcondordb when
// there is one and IRI_METRICS_PERSIST_INTERVAL is not 0, else in memory.
func newPersister(cfg *config.Config, conn *conditionalConn, m *metrics.Metrics, log *slog.Logger) *metrics.Persister {
	o := metrics.PersistOptions{
		Instance:  metricsInstance(cfg),
		Interval:  cfg.Metrics.PersistInterval,
		Retention: cfg.Metrics.History,
		Logger:    log,
	}
	if o.Interval <= 0 {
		o.Interval = time.Minute
		log.Info("metrics: IRI_METRICS_PERSIST_INTERVAL = 0: the counters are kept in memory only")
	} else if conn.err != nil || conn.c == nil || conn.c.Mirror() == nil {
		log.Warn("metrics: no htcondordb to keep the counters in; they start from zero at each restart")
	} else {
		o.DB = store.Mirror{Locator: conn.c.Mirror(), Gate: conn.c.MirrorGate()}
	}
	if conn.err == nil && conn.c != nil && conn.c.Mirror() != nil {
		o.History = htcacct.LocatorMirror{Locator: conn.c.Mirror(), Gate: conn.c.MirrorGate()}
	}
	return m.NewPersister(o)
}

// metricsLoadTimeout bounds the read of the stored counters at start.
const metricsLoadTimeout = 5 * time.Second

// loadMetrics reads the stored counters before anything is served; on
// failure the persister retries, and the served counters start from zero.
func loadMetrics(ctx context.Context, p *metrics.Persister, log *slog.Logger) {
	lctx, cancel := context.WithTimeout(ctx, metricsLoadTimeout)
	defer cancel()
	if err := p.Load(lctx); err != nil {
		log.Warn("metrics: cannot read the stored counters now; they start from zero and are read again later", "error", err)
	}
}

// serveMetrics serves /metrics on ln (IRI_METRICS_LISTEN) until ctx
// ends.
func serveMetrics(ctx context.Context, ln net.Listener, m *metrics.Metrics, log *slog.Logger) error {
	mux := http.NewServeMux()
	mux.Handle(metrics.Path, m.Handler())
	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: config.ReadHeaderTimeout,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	log.Info("serving metrics", "address", ln.Addr().String(), "path", metrics.Path)
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(sctx)
	return nil
}

// metricsRoute answers /metrics on the API's listener with protected and
// passes everything else to next.
func metricsRoute(next, protected http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == metrics.Path {
			protected.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// metricsAccess is who reads /metrics on the API's listener.
func (s *server) metricsAccess(cfg *config.Config, auths []principal.Authenticator) metrics.Access {
	admins := cfg.Admins
	a := metrics.Access{Token: s.rp.metricsToken, Authenticators: auths,
		IsAdmin: func(p principal.Principal) bool { return admin.IsAdmin(admins, p) }}
	if s.id != nil && s.id.guard.Enabled() {
		g := s.id.guard
		a.AccountCheck = func(ctx context.Context, p principal.Principal) (int, string) {
			if ref := g.Check(ctx, p.LocalUser); ref != nil {
				return ref.Status, ref.Detail
			}
			return 0, ""
		}
	}
	return a
}

// probeAll probes the schedd and htcondordb, for the daemon ad and the
// metrics.
func (s *server) probeAll() func(context.Context) {
	schedd := s.probeSchedd()
	return func(ctx context.Context) {
		start := time.Now()
		schedd(ctx)
		if p := s.scheddProbe.Load(); p != nil {
			s.rp.m.Probe("schedd", p.Status == api.Up, time.Since(start))
		} else if s.rp.conn.err != nil {
			s.rp.m.Probe("schedd", false, 0)
		}
		s.probeHTCondorDB(ctx)
	}
}

// probeHTCondorDB asks htcondordb for nothing, timed.
func (s *server) probeHTCondorDB(ctx context.Context) {
	if s.rp.conn.c == nil || s.rp.conn.c.Mirror() == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, status.ProbeTimeout)
	defer cancel()
	m := htcacct.LocatorMirror{Locator: s.rp.conn.c.Mirror()}
	start := time.Now()
	_, err := m.Query(ctx, "jobs", "false", []string{"ClusterId"}, 1)
	s.rp.m.Probe("htcondordb", err == nil, time.Since(start))
}
