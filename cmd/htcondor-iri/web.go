package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/bbockelm/htcondor-iri/auth"
	"github.com/bbockelm/htcondor-iri/auth/jwtauth"
	"github.com/bbockelm/htcondor-iri/backend/apcompute"
	"github.com/bbockelm/htcondor-iri/backend/status"
	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/internal/privdrop"
	"github.com/bbockelm/htcondor-iri/iri"
	"github.com/bbockelm/htcondor-iri/webui"
)

// buildWeb returns the web interface, or nil when IRI_WEB_ENABLE is off.
// It reads the client secret file, so it runs before the server gives up
// root.
func buildWeb(cfg *config.Config, chain *auth.Chain, conn *conditionalConn, st iri.Status, log *slog.Logger) (*webui.Server, error) {
	if !cfg.Web.Enable {
		return nil, nil
	}
	o, err := webui.FromConfig(cfg, chain)
	if err != nil {
		return nil, err
	}
	if conn.err == nil {
		if _, m := apcompute.FromConn(conn.c); m != nil {
			o.Mirror = m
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
		o.Health = func(context.Context) []webui.Check {
			return []webui.Check{
				{Name: "schedd", Status: "down", Detail: reason},
				{Name: "htcondordb", Status: "down", Detail: reason},
			}
		}
	}
	o.Status = st
	o.Logger = log
	s, err := webui.New(o)
	if err != nil {
		return nil, err
	}
	// The server saves sessions after it has given up root.
	if privdrop.Applies(cfg.DropPrivileges) {
		id, err := privdrop.Lookup(context.Background(), cfg.ServiceUser)
		if err == nil {
			err = s.ChownSessions(id.UID, id.GID)
		}
		if err != nil {
			s.Close()
			return nil, fmt.Errorf("web session file: %w", err)
		}
	}
	if err := checkLoginEndpoints(o.Login, log); err != nil {
		s.Close()
		return nil, err
	}
	if webui.DistFS() == nil {
		log.Warn("IRI_WEB_ENABLE: this binary carries no web pages (build it with make build); only login and /web/api are served")
	}
	log.Info("web interface", "provider", cfg.Web.Provider, "client_id", cfg.Web.ClientID, "admins", cfg.Web.Admins)
	return s, nil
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
