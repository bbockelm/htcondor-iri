package main

import (
	"context"
	"log/slog"

	"github.com/bbockelm/htcondor-iri/auth"
	"github.com/bbockelm/htcondor-iri/backend/apcompute"
	"github.com/bbockelm/htcondor-iri/backend/status"
	"github.com/bbockelm/htcondor-iri/internal/config"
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
	if webui.DistFS() == nil {
		log.Warn("IRI_WEB_ENABLE: this binary carries no web pages (build it with make build); only login and /web/api are served")
	}
	log.Info("web interface", "provider", cfg.Web.Provider, "client_id", cfg.Web.ClientID, "admins", cfg.Web.Admins)
	return s, nil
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
