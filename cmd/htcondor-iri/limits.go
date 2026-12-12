package main

import (
	"context"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/internal/ratelimit"
	"github.com/bbockelm/htcondor-iri/iri"
	"github.com/bbockelm/htcondor-iri/issuer"
	"github.com/bbockelm/htcondor-iri/webui"
)

// webLoginPaths are the web interface's login routes, limited as login
// requests when it is mounted.
var webLoginPaths = []string{"/login", "/login/callback"}

// limits are the server's rate limits (IRI_RATE_LIMIT_*): on the requests
// it answers, and on its calls to the schedd and to htcondordb.
type limits struct {
	in     *ratelimit.Incoming
	schedd *ratelimit.Gate
	db     *ratelimit.Gate
}

func buildLimits(cfg *config.Config, log *slog.Logger) *limits {
	l := cfg.Limits
	rate := func(r config.Rate) ratelimit.Rate { return ratelimit.Rate{PerSecond: r.PerSecond, Burst: r.Burst} }
	gate := func(name string, o config.Outgoing) *ratelimit.Gate {
		return ratelimit.NewGate(ratelimit.GateConfig{
			Name: name, Concurrency: o.Concurrency, Rate: rate(o.Rate), MaxWait: l.QueueTimeout, Logger: log,
		})
	}
	return &limits{
		in: ratelimit.NewIncoming(ratelimit.IncomingConfig{
			Global:      rate(l.Global),
			InFlight:    l.InFlight,
			Client:      rate(l.Client),
			Write:       rate(l.Write),
			Login:       rate(l.Login),
			AuthFailure: rate(l.AuthFailure),
			MaxClients:  l.Clients,
		}),
		schedd: gate("schedd", l.Schedd),
		db:     gate("htcondordb", l.HTCondorDB),
	}
}

// attach bounds conn's calls by the outgoing limits. It runs before the
// backends are built from conn.
func (l *limits) attach(conn *conditionalConn) {
	if conn.c != nil {
		conn.c.SetGates(l.schedd, l.db)
	}
}

// wrap puts the request limits in front of h, everything the server
// serves. The issuer's endpoints (off-host) and the web interface's login
// routes take the login limit, and its session routes are counted for the
// session's account. With the web interface on, its static files pay
// only the global caps.
func (l *limits) wrap(h http.Handler, cfg *config.Config, iss *issuer.Issuer, log *slog.Logger) http.Handler {
	login := append([]string(nil), webLoginPaths...)
	if iss != nil {
		login = append(login, iss.Paths()...)
	}
	var unmetered func(*http.Request) bool
	if cfg.Web.Enable {
		unmetered = webui.StaticFile
	}
	return iri.Throttle(h, l.in, iri.ThrottleOptions{
		Unmetered:      unmetered,
		PublicURL:      cfg.PublicURL,
		TrustedProxies: cfg.TrustedProxies,
		LoginPaths:     login,
		SessionCookie:  webui.SessionCookie,
		SessionPrefix:  webui.SessionPrefix,
		Logger:         log,
	})
}

// attrs are the limits' counters, named as attributes of the server's
// daemon ad.
func (l *limits) attrs() map[string]int64 {
	s := l.in.Stats()
	out := map[string]int64{
		"IriRequestsThrottled":  s.TotalRefused(),
		"IriRequestsInFlight":   s.InFlight,
		"IriRateLimitClients":   int64(s.Clients),
		"IriRateLimitEvictions": s.Evicted,
	}
	for reason, n := range s.Refused {
		out["IriRequestsThrottled_"+string(reason)] = n
	}
	for prefix, g := range map[string]*ratelimit.Gate{"IriSchedd": l.schedd, "IriHTCondorDB": l.db} {
		gs := g.Stats()
		out[prefix+"Calls"] = gs.Calls
		out[prefix+"CallsWaited"] = gs.Waited
		out[prefix+"CallsBusy"] = gs.Busy
		out[prefix+"CallsInFlight"] = gs.InFlight
		out[prefix+"CallWaitSeconds"] = int64(gs.WaitTime.Seconds())
	}
	return out
}

// reportEvery is how often report looks for limits that refused or
// delayed something.
const reportEvery = 5 * time.Minute

// report logs the limits' counters every reportEvery in which a request
// was refused or a call waited, until ctx ends.
func (l *limits) report(ctx context.Context, log *slog.Logger) {
	t := time.NewTicker(reportEvery)
	defer t.Stop()
	prev := l.attrs()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		cur := l.attrs()
		if changed(prev, cur, "IriRequestsThrottled", "IriScheddCallsWaited", "IriScheddCallsBusy",
			"IriHTCondorDBCallsWaited", "IriHTCondorDBCallsBusy") {
			args := make([]any, 0, 2*len(cur))
			for _, k := range slices.Sorted(maps.Keys(cur)) {
				args = append(args, k, cur[k])
			}
			log.InfoContext(ctx, "rate limits", args...)
		}
		prev = cur
	}
}

func changed(prev, cur map[string]int64, keys ...string) bool {
	for _, k := range keys {
		if cur[k] != prev[k] {
			return true
		}
	}
	return false
}
