package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	cedarcmd "github.com/htcondor/cedar/commands"
	cedarserver "github.com/htcondor/cedar/server"
	htcconfig "github.com/htcondor/golang-htcondor/config"
	"github.com/htcondor/golang-htcondor/daemon"
	"github.com/htcondor/golang-htcondor/logging"

	"github.com/bbockelm/htcondor-iri/api"
	"github.com/bbockelm/htcondor-iri/auth"
	"github.com/bbockelm/htcondor-iri/auth/testtoken"
	"github.com/bbockelm/htcondor-iri/backend/status"
	"github.com/bbockelm/htcondor-iri/internal/admin"
	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/internal/daemoncmd"
	"github.com/bbockelm/htcondor-iri/internal/iriaudit"
	"github.com/bbockelm/htcondor-iri/internal/metrics"
	"github.com/bbockelm/htcondor-iri/internal/ratelimit"
	"github.com/bbockelm/htcondor-iri/internal/safefs"
	"github.com/bbockelm/htcondor-iri/internal/scimserver"
	"github.com/bbockelm/htcondor-iri/internal/websessions"
	"github.com/bbockelm/htcondor-iri/iri"
	"github.com/bbockelm/htcondor-iri/principal"
	"github.com/bbockelm/htcondor-iri/webui"
)

// AdType is the MyType of the server's collector ad.
const AdType = "IRI"

// healthInterval is how often the schedd is probed for the daemon ad.
const healthInterval = time.Minute

// server is the running daemon: the HTTP API, swapped whole on reconfig,
// and the DaemonCore command socket.
type server struct {
	d       *daemon.Daemon
	rp      *rootParts
	rec     *iriaudit.Recorder
	log     *slog.Logger
	httpLog *slog.Logger
	listen  string // serve -listen, which overrides IRI_LISTEN on every reload

	started  *config.Config // the configuration the server started with
	mu       sync.Mutex     // serializes reloads
	cfg      atomic.Pointer[config.Config]
	chain    atomic.Pointer[auth.Chain] // the current chain; nil: no provider
	handler  atomic.Pointer[http.Handler]
	backends backends                 // the running backends, guarded by mu
	lim      *limits                  // the rate limits, kept across reconfig
	pending  atomic.Pointer[[]string] // settings that take effect at restart
	persist  *metrics.Persister       // the counters' store, kept across reconfig

	// admin is the running admin operations, for the daemon ad and the
	// mode's periodic read.
	admin atomic.Pointer[admin.Service]

	// id is the identity links and the account directory's check; nil
	// in tests that build handlers alone.
	id *identityParts

	scheddProbe atomic.Pointer[status.Probe]
}

func runDaemon(ctx context.Context, d *daemon.Daemon, cfg *config.Config, rp *rootParts, rec *iriaudit.Recorder, log *slog.Logger, listen string) error {
	s := &server{
		d: d, rp: rp, rec: rec, log: log, listen: listen,
		httpLog: d.Logger().Slog(logging.DestinationHTTP),
		started: cfg,
	}
	// One set of limits for the life of the server: a reconfig keeps the
	// buckets. They bound the schedd and htcondordb calls of every backend
	// built on the connection.
	s.lim = buildLimits(cfg, s.httpLog)
	s.lim.attach(rp.conn)
	rp.m.SetLimits(s.lim.in, s.lim.schedd, s.lim.db)
	s.persist = newPersister(cfg, rp.conn, rp.m, log)
	id, err := buildIdentity(cfg, rp.conn, s.chain.Load, rec.Record, s.suspensionHooks().OnChange(), log)
	if err != nil {
		return fmt.Errorf("identity links and account directory: %w", err)
	}
	id.linkSecrets = rp.linkSecrets
	s.id = id
	h, b, err := s.build(cfg, backends{})
	if err != nil {
		return err
	}
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.backends.web != nil {
			s.backends.web.Close()
		}
	}()
	s.handler.Store(&h)
	s.backends = b
	s.admin.Store(b.status.admin)
	s.chain.Store(b.chain)
	s.cfg.Store(cfg)
	s.pending.Store(&[]string{})
	// The backends' background work (the allocation reconciler), taken
	// before a reconfig can discard it.
	bg := takeBackground()
	d.OnReconfig(s.reload)

	cmdLn, srv, az, err := s.commandServer(cfg)
	if err != nil {
		return err
	}
	addrFile, sinful := writeAddressFile(d, log)
	defer removeAddressFile(addrFile, sinful)
	// The stored counters, before anything is served: /metrics continues
	// from them only if they are in place before its first answer.
	loadMetrics(ctx, s.persist, log)

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	startDirectory := func(ctx context.Context) {
		if c := s.id.guard.Checker; c != nil {
			c.Start(ctx)
			log.Info("account directory", "directory", c.Backend().Name(), "cache_ttl", c.TTL())
		}
	}
	// Off-host, the schedd's host verifies the server's tokens with the
	// issuer keys this server serves, and its SciTokens library does not
	// ask again for a while after a fetch fails: the schedd is read only
	// once the issuer is served. Co-located, the directory's first
	// answer is waited for, a few seconds, before anything is served.
	afterServing := cfg.Topology == config.TopologyRemote
	if !afterServing {
		startDirectory(ctx)
		go s.checkScheddConfig(ctx, cfg, log)
	}
	if err := d.Logger().StartMaintenance(ctx); err != nil {
		log.Warn("log maintenance not started", "error", err)
	}
	log.Info("daemon starting", "command_address", d.AdvertisedAddress(), "under_master", d.UnderMaster(),
		"audit_journal", d.Audit() != nil)

	serveCmd := az.Serve(srv, d.Logger().Slog(logging.DestinationCedar))
	return d.Serve(ctx, cmdLn, func(ctx context.Context, ln net.Listener) error {
		var wg sync.WaitGroup
		// The audit recorder's last flush, the collector's INVALIDATE and
		// the HTTP shutdown all finish before the journal closes.
		wg.Go(func() { rec.Run(ctx) })
		wg.Go(func() { s.lim.report(ctx, s.httpLog) })
		wg.Go(func() { s.modeLoop(ctx) })
		// The background work stops, and is waited for, with the rest.
		bctx := ratelimit.Background(ctx)
		for _, f := range bg {
			wg.Go(func() { f(bctx) })
		}
		// The counters' last write comes after the HTTP servers stop.
		pctx, pcancel := context.WithCancel(ratelimit.Background(context.WithoutCancel(ctx)))
		defer pcancel()
		wg.Go(func() { s.persist.Run(pctx) })
		if rp.metricsLn != nil {
			wg.Go(func() {
				if err := serveMetrics(ctx, rp.metricsLn, rp.m, s.httpLog); err != nil && !errors.Is(err, net.ErrClosed) {
					log.Error("metrics listener failed", "error", err)
				}
			})
		}
		wg.Go(func() {
			// The first ad already says whether the schedd answers.
			probe := s.probeAll()
			probe(ctx)
			if cfg.Advertise {
				wg.Go(func() {
					d.Advertise(ctx, daemon.AdvertiseConfig{MyType: AdType, Augment: s.augment, Logger: d.Logger().Slog(logging.DestinationCollector)})
				})
			}
			s.probeLoop(ctx, probe)
		})
		errc := make(chan error, 2)
		go func() { errc <- serveCmd(ctx, ln) }()
		go func() { errc <- serveHTTP(ctx, cfg, rp.httpLn, rp.tlsCfg, s, s.httpLog) }()
		if afterServing {
			wg.Go(func() {
				startDirectory(ctx)
				s.checkScheddConfig(ctx, cfg, log)
			})
		}
		err := <-errc
		cancel()
		err2 := <-errc
		pcancel()
		wg.Wait()
		if ctx.Err() != nil && (errors.Is(err, context.Canceled) || err == nil) {
			err = err2
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, net.ErrClosed) {
			err = nil
		}
		return err
	})
}

// ServeHTTP hands the request to the current API handler, counted under
// the operation the handlers name.
func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.rp.m.Instrument(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		(*s.handler.Load()).ServeHTTP(w, r)
	})).ServeHTTP(w, r)
}

// backends are the backends that keep state between requests, which a
// reconfig carries over when it can.
type backends struct {
	cfg    *config.Config
	status statusParts
	tasks  iri.Tasks
	// chain is the authenticator chain (nil: no provider), and authKnobs
	// the knobs it was built from, with their values.
	chain     *auth.Chain
	authKnobs map[string]knobValue
	// web is the web interface (nil: IRI_WEB_ENABLE off), built from
	// webKey, chain and status.
	web    *webui.Server
	webKey webKey
}

// statusKey is what the Status backend is built from.
type statusKey struct {
	Compute     []config.ComputeResource
	Filesystems []config.Filesystem
	Pelican     string
	PelicanID   string
	FacilityID  string
}

func statusKeyOf(cfg *config.Config) statusKey {
	return statusKey{cfg.Compute, cfg.Filesystems, cfg.PelicanFederation, cfg.PelicanID, cfg.Facility.ID}
}

// knobValue is a knob's value as a lookup returned it.
type knobValue struct {
	v  string
	ok bool
}

// sameKnobs reports whether cfg gives every knob in read the value it had.
func sameKnobs(read map[string]knobValue, cfg *config.Config) bool {
	if read == nil {
		return false
	}
	for k, was := range read {
		v, ok := cfg.Param(k)
		if v != was.v || ok != was.ok {
			return false
		}
	}
	return true
}

// build assembles the API handler for cfg. prev holds the running
// backends: an in-memory Status is kept, with its incidents, and the task
// backend (which remembers the tasks it just deleted) while its settings
// are unchanged.
func (s *server) build(cfg *config.Config, prev backends) (http.Handler, backends, error) {
	// The chain is kept while its knobs are unchanged: it rereads its
	// mapfiles itself, and keeps the keys installed in it.
	chain, authKnobs := prev.chain, prev.authKnobs
	if !sameKnobs(prev.authKnobs, cfg) {
		authKnobs = map[string]knobValue{}
		lookup := func(k string) (string, bool) {
			v, ok := cfg.Param(k)
			authKnobs[k] = knobValue{v, ok}
			return v, ok
		}
		var err error
		var opts []auth.Option
		if s.id != nil {
			opts = append(opts, auth.WithLinks(s.id.links))
		}
		if chain, err = buildChain(lookup, s.log, opts...); err != nil {
			return nil, prev, fmt.Errorf("authentication setup: %w", err)
		}
	}
	var auths []principal.Authenticator
	if chain != nil {
		auths = []principal.Authenticator{chain}
	}
	account, err := buildAccount(cfg, s.rp.conn, s.log)
	if err != nil {
		return nil, prev, fmt.Errorf("account setup: %w", err)
	}
	compute, err := buildCompute(cfg, s.rp.conn, account, s.log)
	if err != nil {
		return nil, prev, fmt.Errorf("compute setup: %w", err)
	}
	next := backends{cfg: cfg, status: prev.status, tasks: prev.tasks, chain: chain, authKnobs: authKnobs}
	if prev.cfg == nil || !reflect.DeepEqual(prev.cfg.Tasks, cfg.Tasks) || !reflect.DeepEqual(prev.cfg.Filesystems, cfg.Filesystems) {
		if next.tasks, err = buildTasks(cfg, s.rp.conn, s.log); err != nil {
			return nil, prev, fmt.Errorf("filesystem task setup: %w", err)
		}
	}
	// The Status backend and the admin operations are kept while their
	// resources are unchanged, and rebuilt for new ones: over the same
	// in-memory store, with its incidents and mode, and starting from the
	// mode the running ones know.
	sp := prev.status
	if prev.cfg == nil || !reflect.DeepEqual(statusKeyOf(prev.cfg), statusKeyOf(cfg)) {
		sp = buildStatus(cfg, s.rp.conn, s.rec.Record, s.log, prev.status, s.id.adminIdentities(s.chain.Load))
	}
	next.status = sp
	st := iri.Status(sp.status)
	// The web interface is kept while what it is built from is unchanged;
	// rebuilt, it reads the sessions from IRI_STATE_DIR, so logins carry
	// over.
	next.webKey = webKeyOf(cfg)
	if prev.web == nil || prev.chain != chain || prev.status.status != sp.status || !reflect.DeepEqual(prev.webKey, next.webKey) {
		if next.web, err = buildWeb(cfg, chain, s.rp.conn, st, s.rp.webSecret, s.rp.grants, s.persist, s.id, s.log); err != nil {
			return nil, prev, fmt.Errorf("web interface setup: %w", err)
		}
	} else {
		next.web = prev.web
	}
	apiAuths := auths
	if next.web != nil {
		// The pages call the API with session tokens.
		apiAuths = append([]principal.Authenticator{next.web.SessionTokens()}, auths...)
	}
	s.rp.m.SetResources(resourceIDs(cfg))
	h := iri.New(iri.Deps{
		Catalog:        cfg.Catalog(time.Now()),
		PublicURL:      cfg.PublicURL,
		TrustedProxies: cfg.TrustedProxies,
		Authenticators: apiAuths,
		// An upload's body is bounded by the task backend's own limit.
		MaxRequestBytes: cfg.HTTP.MaxRequestBytes,
		MaxUploadBytes:  cfg.Tasks.UploadLimit,
		Status:          st,
		Account:         account,
		Storage:         buildStorage(cfg),
		Compute:         s.rp.m.Compute(s.rec.Compute(compute)),
		Tasks:           s.rp.m.Tasks(s.rec.Tasks(next.tasks)),
		Extensions:      sp.admin.Extensions(),
		Admins:          func(p principal.Principal) bool { return admin.IsAdmin(cfg.Admins, p) },
		WriteGate:       sp.admin.WriteGate,
		Logger:          s.httpLog,
		AuthRefused: func(ctx context.Context, err error) {
			s.rp.m.Auth(refusedProvider(err), metrics.AuthRefused, iriaudit.RefusalReason(err))
			s.rec.AuthRefusedFunc(ctx, err)
		},
		AccountCheck: s.accountCheck(),
		AuthAccepted: func(_ context.Context, p principal.Principal) {
			provider := p.Provider
			if p.Session != "" {
				provider = "web_session"
			}
			s.rp.m.Auth(provider, metrics.AuthAccepted, "")
		},
	})
	if next.web != nil {
		h = next.web.Mount(h)
		s.rp.m.SetWebGauges(next.web.ActiveSessions, next.web.ActiveStreams)
	} else {
		s.rp.m.SetWebGauges(nil, nil)
	}
	if s.rp.iss != nil {
		h = s.rp.iss.Mount(h)
	}
	if cfg.SCIM.Enable && s.id != nil {
		sc, err := scimserver.New(scimserver.Options{
			Linker: s.id.linker, Providers: s.id.adminIdentities(s.chain.Load).Providers,
			ClientsFile: cfg.SCIM.ClientsFile, PublicURL: cfg.PublicURL, Logger: s.httpLog,
		})
		if err != nil {
			return nil, prev, fmt.Errorf("SCIM identities: %w", err)
		}
		h = sc.Mount(h)
	}
	h = metricsRoute(h, s.rp.m.Protected(s.metricsAccess(cfg, apiAuths)))
	if s.lim != nil {
		h = s.lim.wrap(h, cfg, s.rp.iss, s.httpLog)
	}
	return h, next, nil
}

// reload applies a reconfig: the API is rebuilt from the new
// configuration, except for the settings only a restart applies, which
// keep their running values and are logged. A configuration the server
// refuses leaves the running one in place.
func (s *server) reload(hc *htcconfig.Config) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, err := config.FromParams(hc)
	if err != nil {
		s.log.Error("reconfig: configuration refused; the running configuration stays", "error", err)
		return
	}
	if s.listen != "" {
		cur.Listen = s.listen
	}
	// The ids: ids.json in the state directory the server started with,
	// extended with the resources the configuration adds.
	cur.StateDir = s.started.StateDir
	if err := cur.ResolveIDs(true); err != nil {
		s.log.Error("reconfig: the running configuration stays", "error", err)
		return
	}
	logIDs(cur, s.log)
	merged, pending := liveConfig(s.started, cur)
	for _, w := range merged.Warnings {
		s.log.Warn("configuration", "warning", w)
	}
	h, b, err := s.build(merged, s.backends)
	// The rebuilt account backend registered another reconciler; the one
	// started with the server goes on (its settings need a restart).
	discardBackground()
	if err != nil {
		if b.web != nil && b.web != s.backends.web {
			b.web.Close()
		}
		s.log.Error("reconfig: the running configuration stays", "error", err)
		return
	}
	// The configuration first: a test-token request arriving from here on
	// sees IRI_TEST_TOKENS as it is now, so none installs a key after the
	// keys are dropped below.
	keptChain := b.chain == s.backends.chain
	s.cfg.Store(merged)
	s.chain.Store(b.chain)
	if keptChain {
		// A kept chain keeps its temporary keys, unless test tokens are
		// now off.
		dropTestKeys(merged, b.chain, s.log)
	}
	s.handler.Store(&h)
	if old := s.backends.web; old != nil && old != b.web {
		// Requests still in flight on the old interface finish; it only
		// stops purging sessions, which the new one does.
		old.Close()
	}
	s.backends = b
	s.admin.Store(b.status.admin)
	s.pending.Store(&pending)
	for _, k := range pending {
		s.log.Warn("reconfig: setting changed; it takes effect when the server restarts", "setting", k)
	}
	s.log.Info("reconfig: configuration applied")
}

// dropTestKeys is applyTestTokenSetting; tests watch it.
var dropTestKeys = applyTestTokenSetting

// restartOnly are the settings a reconfig does not apply: each one's knob
// names and the field it sets.
var restartOnly = []struct {
	knobs string
	get   func(*config.Config) any
	set   func(dst, src *config.Config)
}{
	{"IRI_BACKEND", func(c *config.Config) any { return c.Backend }, func(d, s *config.Config) { d.Backend = s.Backend }},
	{"IRI_TOPOLOGY", func(c *config.Config) any { return c.Topology }, func(d, s *config.Config) { d.Topology = s.Topology }},
	{"IRI_USER_CREDENTIALS", func(c *config.Config) any { return c.UserCredentials }, func(d, s *config.Config) { d.UserCredentials = s.UserCredentials }},
	{"IRI_SCHEDD_NAME", func(c *config.Config) any { return c.ScheddName }, func(d, s *config.Config) { d.ScheddName = s.ScheddName }},
	{"IRI_SCHEDD_ADDRESS", func(c *config.Config) any { return c.ScheddAddress }, func(d, s *config.Config) { d.ScheddAddress = s.ScheddAddress }},
	{"IRI_HTCONDORDB_ADDRESS", func(c *config.Config) any { return c.HTCondorDBAddress }, func(d, s *config.Config) { d.HTCondorDBAddress = s.HTCondorDBAddress }},
	{"IRI_LISTEN", func(c *config.Config) any { return c.Listen }, func(d, s *config.Config) { d.Listen = s.Listen }},
	{"IRI_TLS_*", tlsSettings, func(d, s *config.Config) {
		d.TLSCertFile, d.TLSKeyFile, d.TLSSource, d.TLSProblem = s.TLSCertFile, s.TLSKeyFile, s.TLSSource, s.TLSProblem
	}},
	{"IRI_HTTP_READ_TIMEOUT", func(c *config.Config) any { return c.HTTP.ReadTimeout }, func(d, s *config.Config) { d.HTTP.ReadTimeout = s.HTTP.ReadTimeout }},
	{"IRI_HTTP_WRITE_TIMEOUT", func(c *config.Config) any { return c.HTTP.WriteTimeout }, func(d, s *config.Config) { d.HTTP.WriteTimeout = s.HTTP.WriteTimeout }},
	{"IRI_HTTP_IDLE_TIMEOUT", func(c *config.Config) any { return c.HTTP.IdleTimeout }, func(d, s *config.Config) { d.HTTP.IdleTimeout = s.HTTP.IdleTimeout }},
	{"IRI_SERVICE_USER", func(c *config.Config) any { return c.ServiceUser }, func(d, s *config.Config) { d.ServiceUser = s.ServiceUser }},
	{"IRI_DROP_PRIVILEGES", func(c *config.Config) any { return c.DropPrivileges }, func(d, s *config.Config) { d.DropPrivileges = s.DropPrivileges }},
	{"IRI_STATUS_STORE", func(c *config.Config) any { return c.StatusStore }, func(d, s *config.Config) { d.StatusStore = s.StatusStore }},
	{"IRI_STATE_DIR", func(c *config.Config) any { return c.StateDir }, func(d, s *config.Config) { d.StateDir = s.StateDir }},
	// The facility's id names the allocations the reconciler keeps.
	{"IRI_FACILITY_ID", func(c *config.Config) any { return c.Facility.ID }, func(d, s *config.Config) { d.Facility.ID = s.Facility.ID }},
	{"IRI_LOG", func(c *config.Config) any { return c.LogFile }, func(d, s *config.Config) { d.LogFile = s.LogFile }},
	{"IRI_COMMAND_LISTEN", func(c *config.Config) any { return c.CommandListen }, func(d, s *config.Config) { d.CommandListen = s.CommandListen }},
	{"IRI_ADVERTISE", func(c *config.Config) any { return c.Advertise }, func(d, s *config.Config) { d.Advertise = s.Advertise }},
	{"IRI_WEB_ENABLE", func(c *config.Config) any { return c.Web.Enable }, func(d, s *config.Config) { d.Web.Enable = s.Web.Enable }},
	{"IRI_WEB_CLIENT_SECRET_FILE", func(c *config.Config) any { return c.Web.ClientSecretFile }, func(d, s *config.Config) { d.Web.ClientSecretFile = s.Web.ClientSecretFile }},
	{"IRI_ACCOUNT_SOURCE", func(c *config.Config) any { return c.AccountSource }, func(d, s *config.Config) { d.AccountSource = s.AccountSource }},
	{"IRI_ACCOUNT_ALLOCATIONS", func(c *config.Config) any { return c.AccountAllocations }, func(d, s *config.Config) { d.AccountAllocations = s.AccountAllocations }},
	{"IRI_ACCOUNT_ATTRIBUTE", func(c *config.Config) any { return c.AccountAttribute }, func(d, s *config.Config) { d.AccountAttribute = s.AccountAttribute }},
	{"IRI_ACCOUNT_CORES_PER_NODE", func(c *config.Config) any { return c.AccountCoresPerNode }, func(d, s *config.Config) { d.AccountCoresPerNode = s.AccountCoresPerNode }},
	{"IRI_ALLOCATION_*", func(c *config.Config) any { return c.Allocations }, func(d, s *config.Config) { d.Allocations = s.Allocations }},
	{"IRI_RATE_LIMIT_*", func(c *config.Config) any { return c.Limits }, func(d, s *config.Config) { d.Limits = s.Limits }},
	{"IRI_ISSUER_*", issuerSettings, func(d, s *config.Config) { d.Issuer = s.Issuer }},
	{"IRI_METRICS_*", func(c *config.Config) any { return c.Metrics }, func(d, s *config.Config) { d.Metrics = s.Metrics }},
	{"IRI_ACCOUNT_DIRECTORY*", func(c *config.Config) any { return c.Directory }, func(d, s *config.Config) { d.Directory = s.Directory }},
	{"IRI_LINK_CACHE_TTL,IRI_IDENTITY_STORE", func(c *config.Config) any { return [2]any{c.Links.CacheTTL, c.Links.Store} }, func(d, s *config.Config) {
		d.Links.CacheTTL, d.Links.Store = s.Links.CacheTTL, s.Links.Store
	}},
}

// accountCheck is the API's per-request account check, nil when the
// directory is not checked.
func (s *server) accountCheck() func(context.Context, principal.Principal) *iri.Error {
	if s.id == nil || !s.id.guard.Enabled() {
		return nil
	}
	g := s.id.guard
	return func(ctx context.Context, p principal.Principal) *iri.Error {
		if ref := g.Check(ctx, p.LocalUser); ref != nil {
			return ref.Problem()
		}
		return nil
	}
}

// tlsSettings are the knobs the TLS key pair comes from, as configured:
// which pair they resolve to depends on what the reading account can
// open, and after the drop the server cannot open the key it serves.
func tlsSettings(c *config.Config) any {
	var out [4]string
	for i, k := range []string{"IRI_TLS_CERTIFICATE_FILE", "IRI_TLS_KEY_FILE", "AUTH_SSL_SERVER_CERTFILE", "AUTH_SSL_SERVER_KEYFILE"} {
		v, ok := c.Param(k)
		if ok {
			v = "=" + v
		}
		out[i] = v
	}
	return out
}

// issuerSettings are the issuer's settings, which matter only off-host.
func issuerSettings(c *config.Config) any {
	if c.Topology != config.TopologyRemote {
		return nil
	}
	return c.Issuer
}

// liveConfig is cur with the settings only a restart applies taken from
// started, and the knobs of those that differ.
func liveConfig(started, cur *config.Config) (*config.Config, []string) {
	merged := *cur
	var pending []string
	for _, r := range restartOnly {
		if !reflect.DeepEqual(r.get(started), r.get(cur)) {
			pending = append(pending, r.knobs)
		}
		r.set(&merged, started)
	}
	return &merged, pending
}

// commandServer resolves the command socket (inherited from
// condor_master, registered with a shared port server, or the one bound
// before the drop) and builds the cedar server for it: the DaemonCore
// commands, AUDIT_READ, IRI_RECORD_EVENT and whatever daemoncmd hooks add.
func (s *server) commandServer(cfg *config.Config) (net.Listener, *cedarserver.Server, *daemon.Authz, error) {
	ln, err := s.d.Listener(func() (net.Listener, error) {
		if s.rp.cmdLn != nil {
			ln := s.rp.cmdLn
			s.rp.cmdLn = nil
			return ln, nil
		}
		return net.Listen("tcp", cfg.CommandListen)
	})
	if s.rp.cmdLn != nil {
		// A shared port server took the daemon instead.
		_ = s.rp.cmdLn.Close()
		s.rp.cmdLn = nil
	}
	if err != nil {
		return nil, nil, nil, fmt.Errorf("command socket: %w", err)
	}
	sec, err := s.d.ServerSecurityConfig(cedarcmd.DC_NOP, "READ")
	if err != nil {
		_ = ln.Close()
		return nil, nil, nil, fmt.Errorf("command socket security: %w", err)
	}
	srv := cedarserver.New(sec)
	if err := s.d.InstallSecurityLevels(srv); err != nil {
		_ = ln.Close()
		return nil, nil, nil, fmt.Errorf("command socket security: %w", err)
	}
	names := map[int]string{testtoken.Command: "IRI_TEST_TOKEN"}
	az, err := s.d.NewAuthz(daemon.AuthzOptions{CommandNames: names})
	if err != nil {
		_ = ln.Close()
		return nil, nil, nil, fmt.Errorf("command socket authorization: %w", err)
	}
	srv.Authorizer = az.Authorize
	s.d.RegisterDefaultCommands(srv)

	handle := func(cmd int, name string, fn cedarserver.HandlerFunc, perms ...string) {
		names[cmd] = name
		srv.Handle(cmd, fn, perms...)
	}
	handle(daemoncmd.RecordEvent, daemoncmd.Names[daemoncmd.RecordEvent], daemoncmd.RecordEventHandler(s.rec.Record), "ADMINISTRATOR")
	handle(daemoncmd.RevokeWebSessions, daemoncmd.Names[daemoncmd.RevokeWebSessions], websessions.Handler(websessions.Options{
		Revoker: s.webRevoker, Logger: s.log, Audit: webSessionsAudit(s.rec.Record),
	}), websessions.Permission)
	daemoncmd.Install(&daemoncmd.Context{
		Handle: handle, Server: srv, Record: s.rec.Record, Logger: s.log,
		Config: s.cfg.Load,
		Chain:  s.chain.Load,
	})
	return ln, srv, az, nil
}

func init() {
	// The changes the admin (mode, incident, event, resource), issuer,
	// allocation and resource rename commands make.
	daemoncmd.AllowReport(iriaudit.Incident, iriaudit.StatusEvent, iriaudit.Mode, iriaudit.ResourceStatus, iriaudit.IssuerKey, iriaudit.Allocation, iriaudit.ResourceRename)
	// The test-token key installation (IRI_TEST_TOKENS), on the current
	// configuration and chain.
	daemoncmd.Register(func(c *daemoncmd.Context) {
		current := func() (*config.Config, *auth.Chain) { return c.Config(), c.Chain() }
		if err := registerTestTokenCommand(c.Server, current, c.Logger, c.Record); err != nil {
			c.Logger.Error("test-token command not registered", "error", err)
		}
	})
}

// writeAddressFile writes the command address to IRI_ADDRESS_FILE
// (default $(LOG)/iri/.iri_address), where HTCondor's tools and the
// server's own commands find it: a new file renamed into place, in a
// directory the server owns.
func writeAddressFile(d *daemon.Daemon, log *slog.Logger) (path, sinful string) {
	path = addressFile(d.Config())
	addr := d.AdvertisedAddress()
	if path == "" || addr == "" {
		return "", ""
	}
	if !strings.HasPrefix(addr, "<") {
		addr = "<" + addr + ">"
	}
	body := addr + "\n" + daemon.CondorVersion() + "\n" + daemon.CondorPlatform() + "\n"
	if err := safefs.WriteFile(path, []byte(body), 0o644, safefs.Process()); err != nil {
		log.Warn("cannot write the address file; HTCondor's tools and the incident, event and issuer commands will not find the server", "path", path, "error", err)
		return "", ""
	}
	return path, addr
}

// removeAddressFile removes the address file if it still names sinful:
// one another server has written since stays.
func removeAddressFile(path, sinful string) {
	if path == "" {
		return
	}
	_ = safefs.RemoveIf(path, func(head []byte) bool {
		first, _, _ := strings.Cut(string(head), "\n")
		return strings.TrimSpace(first) == sinful
	})
}

// refusedProvider is the provider that refused a token: the first one
// the chain offered it to, or "none".
func refusedProvider(err error) string {
	var pe *auth.ProviderError
	if errors.As(err, &pe) {
		return pe.Provider
	}
	return "none"
}

// probeSchedd returns a function that probes the schedd and keeps the
// result for the daemon ad; it does nothing without a schedd connection.
func (s *server) probeSchedd() func(context.Context) {
	if s.rp.conn.c == nil {
		return func(context.Context) {}
	}
	probe := status.ScheddProbe(s.rp.conn.c, false)
	return func(ctx context.Context) {
		p := probe(ctx)
		s.scheddProbe.Store(&p)
	}
}

// probeLoop runs probe every healthInterval until ctx ends.
func (s *server) probeLoop(ctx context.Context, probe func(context.Context)) {
	t := time.NewTicker(healthInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			probe(ctx)
		}
	}
}

// modeInterval is how often the server reads the service mode when no
// request asks for it, so a mode past its until-time is stored as ended.
const modeInterval = 30 * time.Second

// modeLoop asks for the mode every modeInterval until ctx ends; a copy
// older than its TTL is then read again (admin.Service.State).
func (s *server) modeLoop(ctx context.Context) {
	t := time.NewTicker(modeInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if a := s.admin.Load(); a != nil {
				a.State()
			}
		}
	}
}

// adErrorLimit bounds an error in the daemon ad.
const adErrorLimit = 160

var (
	adSinful  = regexp.MustCompile(`<[^<>]*>`)
	adAddress = regexp.MustCompile(`\b(\d{1,3}(\.\d{1,3}){3}|\[[0-9A-Fa-f:.]+\])(:\d+)?\b|\[[0-9A-Fa-f:.]+\](:\d+)?`)
	adPath    = regexp.MustCompile(`(^|[\s"'(=])(/[^\s"';,):]*)`)
	adSpace   = regexp.MustCompile(`\s+`)
)

// adError is an error as the daemon ad carries it: addresses and paths
// replaced, white space collapsed, at most adErrorLimit bytes. The full
// error is in the server's log.
func adError(s string) string {
	s = adSinful.ReplaceAllString(s, "<address>")
	s = adAddress.ReplaceAllString(s, "<address>")
	s = adPath.ReplaceAllString(s, "${1}<path>")
	s = strings.TrimSpace(adSpace.ReplaceAllString(s, " "))
	if len(s) > adErrorLimit {
		s = s[:adErrorLimit-3] + "..."
	}
	return s
}

// clipAd is administrator text as the daemon ad carries it: white space
// collapsed, at most adErrorLimit bytes.
func clipAd(s string) string {
	s = strings.TrimSpace(adSpace.ReplaceAllString(s, " "))
	if len(s) > adErrorLimit {
		s = s[:adErrorLimit-3] + "..."
	}
	return s
}

// augment adds the server's attributes to its daemon ad.
func (s *server) augment(ad *classad.ClassAd) {
	cfg := s.cfg.Load()
	ad.InsertAttrString("IriVersion", version)
	ad.InsertAttrString("IriBackend", string(cfg.Backend))
	ad.InsertAttrString("IriTopology", string(cfg.Topology))
	if cfg.PublicURL != "" {
		ad.InsertAttrString("IriPublicURL", cfg.PublicURL)
	}
	if s.rp.httpLn != nil {
		ad.InsertAttrString("IriListenAddress", s.rp.httpLn.Addr().String())
	}
	if cfg.Facility.ID != "" {
		ad.InsertAttrString("IriFacilityID", cfg.Facility.ID)
	}
	if n := joinNonEmpty(" ", cfg.ScheddName, cfg.ScheddAddress); n != "" {
		ad.InsertAttrString("IriSchedd", n)
	}
	// The counters are the ones /metrics serves.
	served := s.rp.m.Served()
	ad.InsertAttr("IriRequests", int64(served.Sum(metrics.Namespace+"_http_requests_total")))
	ad.InsertAttr("IriServerErrors", int64(served.SumIf(metrics.Namespace+"_http_requests_total", func(l map[string]string) bool {
		return strings.HasPrefix(l["code"], "5")
	})))
	ad.InsertAttr("IriAuthRefused", int64(served.Sum(metrics.Namespace+"_auth_total", "outcome", metrics.AuthRefused)))
	if p := s.scheddProbe.Load(); p != nil {
		ad.InsertAttrBool("IriScheddReachable", p.Status == api.Up)
		if p.Reason != "" {
			ad.InsertAttrString("IriScheddError", adError(p.Reason))
		}
	} else if s.rp.conn.err != nil {
		ad.InsertAttrBool("IriScheddReachable", false)
		ad.InsertAttrString("IriScheddError", adError(s.rp.conn.err.Error()))
	}
	if s.rp.conn.c != nil && s.rp.conn.c.Mirror() != nil {
		h := s.rp.conn.c.Mirror().Health()
		ad.InsertAttrBool("IriHTCondorDBDiscovered", h.Info != nil)
		if !h.LastDialAttempt.IsZero() {
			ad.InsertAttrBool("IriHTCondorDBReachable", h.LastDialError == "")
		}
		if e := joinNonEmpty("; ", h.LastError, h.LastDialError); e != "" {
			ad.InsertAttrString("IriHTCondorDBError", adError(e))
		}
	}
	if a := s.admin.Load(); a != nil {
		m := a.Mode()
		ad.InsertAttrString("IriServiceMode", m.Mode)
		if m.Message != "" {
			ad.InsertAttrString("IriServiceMessage", clipAd(m.Message))
		}
		if m.Until != nil {
			ad.InsertAttr("IriServiceUntil", m.Until.Unix())
		}
	}
	if s.lim != nil {
		for k, v := range s.lim.servedAttrs(served) {
			ad.InsertAttr(k, v)
		}
	}
	if p := *s.pending.Load(); len(p) > 0 {
		ad.InsertAttrString("IriRestartNeeded", strings.Join(p, ","))
	}
}
