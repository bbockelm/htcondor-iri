package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bbockelm/htcondor-iri/auth"
	"github.com/bbockelm/htcondor-iri/auth/jwtauth"
	"github.com/bbockelm/htcondor-iri/backend/apcompute"
	"github.com/bbockelm/htcondor-iri/backend/status"
	"github.com/bbockelm/htcondor-iri/grant"
	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/internal/privdrop"
	"github.com/bbockelm/htcondor-iri/internal/safefs"
	"github.com/bbockelm/htcondor-iri/internal/selftest"
	"github.com/bbockelm/htcondor-iri/iri"
	"github.com/bbockelm/htcondor-iri/webui"
)

// webSecret reads IRI_WEB_CLIENT_SECRET_FILE, "" for a public client. It
// runs before the server gives up root; the secret is kept for the life
// of the process.
func webSecret(cfg *config.Config) (string, error) {
	if !cfg.Web.Enable || cfg.Web.ClientSecretFile == "" {
		return "", nil
	}
	b, err := os.ReadFile(cfg.Web.ClientSecretFile)
	if err != nil {
		return "", fmt.Errorf("IRI_WEB_CLIENT_SECRET_FILE: %w", err)
	}
	secret := strings.TrimSpace(string(b))
	if secret == "" {
		return "", errors.New("IRI_WEB_CLIENT_SECRET_FILE is empty")
	}
	return secret, nil
}

// prepareWebSessions gives IRI_STATE_DIR, the session file and its lock
// file, where they exist, to id, so the server keeps saving web sessions
// after it gives up root. The directory and files are opened without
// following symbolic links and changed through their descriptors; a file
// with more than one link, or owned by another account, is refused.
func prepareWebSessions(cfg *config.Config, id privdrop.Identity) error {
	if !cfg.Web.Enable {
		return nil
	}
	o := safefs.Owner{UID: id.UID, GID: id.GID, Chown: true}
	if err := safefs.EnsureDir(cfg.StateDir, 0o700, o); err != nil {
		return fmt.Errorf("web session file: IRI_STATE_DIR: %w", err)
	}
	if err := safefs.ChownFiles(cfg.StateDir, o, webui.SessionFileName, webui.SessionFileName+".lock"); err != nil {
		return fmt.Errorf("web session file: %w", err)
	}
	return nil
}

// buildWeb returns the web interface, or nil when IRI_WEB_ENABLE is off.
// secret is the client secret webSecret read at start; grants, when not
// nil, keep the grant each htcondor-api login gives.
func buildWeb(cfg *config.Config, chain *auth.Chain, conn *conditionalConn, st iri.Status, secret string, grants *grant.Credentials,
	hours webui.Hours, ip *identityParts, log *slog.Logger) (*webui.Server, error) {
	if !cfg.Web.Enable {
		return nil, nil
	}
	noFile := *cfg
	noFile.Web.ClientSecretFile = ""
	o, err := webui.FromConfig(&noFile, chain)
	if err != nil {
		return nil, err
	}
	o.Login.ClientSecret = secret
	o.About.Version, o.About.Started, o.About.BehindAfter = version, started, selftest.MirrorLagWarn
	if grants != nil && o.Login.Site != nil {
		o.Login.Grants = grants
		grants.SetSite(grant.Site{Provider: o.Login.Site, ClientID: o.Login.ClientID, ClientSecret: secret})
	}
	if conn.err == nil {
		if _, m := apcompute.FromConn(conn.c); m != nil {
			o.Mirror = m
			if w, ok := m.(apWatcher); ok {
				o.Watcher = watcher{w}
			}
		}
		o.About.Schedd = selftest.ConnSchedd{Conn: conn.c}.Version
		if o.Mirror != nil {
			o.About.JobQueue = jobQueueFreshness(selftest.ConnMirror{Conn: conn.c})
		}
		probe := status.ScheddProbe(conn.c, cfg.Backend == config.BackendAP)
		mirror := o.Mirror
		o.Health = func(ctx context.Context) []webui.Check {
			pr := probe(ctx)
			checks := []webui.Check{{Name: "schedd", Status: string(pr.Status), Detail: pr.Reason}}
			return append(checks, mirrorCheck(ctx, mirror))
		}
	} else {
		reason := conn.err.Error()
		o.About.Schedd = func(context.Context) (string, string, error) { return "", "", conn.err }
		o.About.JobQueue = func(context.Context) (webui.Freshness, error) { return webui.Freshness{}, conn.err }
		o.Health = func(context.Context) []webui.Check {
			return []webui.Check{
				{Name: "schedd", Status: "down", Detail: reason},
				{Name: "htcondordb", Status: "down", Detail: reason},
			}
		}
	}
	o.Status = st
	o.Logger = log
	o.Metrics = conn.m
	if hours != nil {
		o.Hours = hours
	}
	o.CoresPerNode = cfg.AccountCoresPerNode
	if ip != nil {
		o.Guard = ip.guard
		o.Linking.Linker = ip.linker
		secrets := ip.linkSecrets
		o.Linking.Providers = func() []webui.LinkProvider { return linkProviders(chain, secrets) }
		checkLinkProviders(linkProviders(chain, secrets), log)
	}
	if err := checkLoginEndpoints(o.Login, log); err != nil {
		return nil, err
	}
	s, err := webui.New(o)
	if err != nil {
		return nil, err
	}
	if webui.DistFS() == nil {
		log.Warn("IRI_WEB_ENABLE: this binary carries no web pages (build it with make build); only login and /web/api are served")
	}
	log.Info("web interface", "provider", cfg.Web.Provider, "client_id", cfg.Web.ClientID, "admins", cfg.Admins, "scopes", o.Login.Scopes)
	return s, nil
}

// webKey is what the web interface is built from besides the chain, the
// status backend and the schedd connection: a reconfig that leaves it,
// the chain and the status backend alone keeps the running interface.
type webKey struct {
	Web       config.Web
	Admins    []string
	PublicURL string
	Facility  string
	Resources []config.ResourceSummary
	Docs      any
	// What /web/api/info reports beside the resources.
	Limits    webui.Limits
	MultiNode string
	Backend   config.Backend
}

func webKeyOf(cfg *config.Config) webKey {
	return webKey{
		Web: cfg.Web, Admins: cfg.Admins, PublicURL: cfg.PublicURL, Facility: cfg.Facility.Name, Resources: cfg.Resources(), Docs: webui.DocsValues(cfg),
		Limits:    webui.Limits{Upload: cfg.Tasks.UploadLimit, Download: cfg.Tasks.DownloadLimit, View: cfg.Tasks.ViewLimit},
		MultiNode: cfg.CE.MultiNode, Backend: cfg.Backend,
	}
}

// checkLoginEndpoints reads the login provider's discovery document once
// at start. A document without authorization and token endpoints is a
// configuration error; an issuer that cannot be reached now is only
// logged, since it may be back before anyone logs in. The document is
// fetched apart from the provider's own cache, so a failure here does not
// hold back the provider's first fetch.
func checkLoginEndpoints(l webui.Login, log *slog.Logger) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if l.Site != nil {
		if _, err := l.Site.Metadata(ctx); err != nil {
			log.Warn("web interface: htcondor-api's authorization server metadata cannot be read now", "provider", l.ProviderName, "url", l.Site.MetadataURL(), "error", err)
		}
		return nil
	}
	url := l.Provider.DiscoveryURL()
	d, err := fetchDiscovery(ctx, l.Provider.HTTPClient(), url)
	if err != nil {
		log.Warn("web interface: the login provider's discovery document cannot be read now", "provider", l.ProviderName, "url", url, "error", err)
		return nil
	}
	if d.AuthorizationEndpoint == "" || d.TokenEndpoint == "" {
		return fmt.Errorf("IRI_WEB_PROVIDER: the discovery document of %s (%s) names no authorization_endpoint or token_endpoint", l.ProviderName, url)
	}
	return nil
}

// checkLinkProviders reads each browser-link provider's discovery
// document once at start: an issuer that gives only pairwise subjects
// cannot prove the subject its tokens carry, and is logged as an error
// (its browser links are refused). As in checkLoginEndpoints, the
// document is fetched apart from the provider's cache: the provider may
// also be the login provider, and a failure here must not hold back its
// first fetch.
func checkLinkProviders(ps []webui.LinkProvider, log *slog.Logger) {
	for _, p := range ps {
		if p.Settings.ClientID == "" || !p.Prover.HasDiscovery() {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		d, err := fetchDiscovery(ctx, p.Prover.HTTPClient(), p.Prover.DiscoveryURL())
		cancel()
		switch {
		case err != nil:
			log.Warn("identity links: the provider's discovery document cannot be read now", "provider", p.Settings.Provider, "error", err)
		case len(d.SubjectTypes) > 0 && !slices.Contains(d.SubjectTypes, "public"):
			log.Error("identity links: the provider's issuer gives only pairwise subjects; its browser links are refused", "provider", p.Settings.Provider)
		}
	}
}

func fetchDiscovery(ctx context.Context, client *http.Client, url string) (jwtauth.Discovery, error) {
	var d jwtauth.Discovery
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return d, err
	}
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return d, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return d, fmt.Errorf("%s answered %s", url, resp.Status)
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&d)
	return d, err
}

// mirrorCheck asks htcondordb for nothing: it answers when it is reachable
// and accepts the server's credential.
func mirrorCheck(ctx context.Context, m webui.Mirror) webui.Check {
	c := webui.Check{Name: "htcondordb"}
	if m == nil {
		c.Status, c.Detail = "down", "no htcondordb is configured (COLLECTOR_HOST or IRI_HTCONDORDB_ADDRESS)"
		return c
	}
	ctx, cancel := context.WithTimeout(ctx, status.ProbeTimeout)
	defer cancel()
	if _, err := m.Query(ctx, "jobs", "false", []string{"ClusterId"}, 1); err != nil {
		c.Status, c.Detail = "down", err.Error()
		return c
	}
	c.Status = "up"
	return c
}

// jobQueueFreshness reads htcondordb's advertisement through m, as the
// self-test does, for the server info page.
func jobQueueFreshness(m selftest.Mirror) func(context.Context) (webui.Freshness, error) {
	return func(ctx context.Context) (webui.Freshness, error) {
		info, err := m.Discover(ctx)
		if err != nil {
			return webui.Freshness{}, err
		}
		return webui.Freshness{
			Name:                    info.Name,
			Address:                 info.Address,
			Schedd:                  info.MirroredScheddName,
			ScheddAddress:           info.MirroredScheddAddress,
			JobQueueReported:        info.Syncing && info.JobQueueReported,
			CaughtUp:                info.JobQueueCaughtUp,
			SecondsSinceSync:        info.JobQueueSecondsSync,
			LagBytes:                info.JobQueueLagBytes,
			LagReported:             info.JobQueueLagReported,
			HistoryReported:         info.HistoryReported,
			HistorySecondsSinceSync: info.SecondsSinceSync,
			HistoryLagBytes:         info.HistoryLagBytes,
			HistoryLagReported:      info.HistoryLagReported,
			HistoryGap:              info.HistoryGap,
		}, nil
	}
}

// apWatcher is the AP mirror's watch of a table.
type apWatcher interface {
	Watch(ctx context.Context, table string) (<-chan apcompute.WatchEvent, func(), error)
}

// watcher adapts the AP mirror's watch to the web interface's.
type watcher struct{ w apWatcher }

func (a watcher) Watch(ctx context.Context, table string) (<-chan webui.WatchEvent, func(), error) {
	in, stop, err := a.w.Watch(ctx, table)
	if err != nil {
		return nil, nil, err
	}
	out := make(chan webui.WatchEvent)
	quit := make(chan struct{})
	go func() {
		defer close(out)
		for ev := range in {
			select {
			case out <- webui.WatchEvent{Kind: ev.Kind, Key: ev.Key, AdText: ev.AdText}:
			case <-quit:
				return
			}
		}
	}()
	var once sync.Once
	return out, func() { once.Do(func() { close(quit); stop() }) }, nil
}
