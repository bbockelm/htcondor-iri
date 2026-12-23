// Command iri-webui-fixtureserver serves the web interface and the IRI
// API exactly as `htcondor-iri serve` builds them from an HTCondor
// configuration (webui.FromConfig, auth.FromConfig, iri.New), with the
// htcondordb mirror replaced by a fixture of job ads and the compute
// backend by an in-memory one (test/webui/fakecompute), so the browser tests
// see jobs and tasks of several users without a schedd. Like the real
// mirror it answers every query with ads of every user; the web interface
// must keep them apart. For tests only.
//
//	iri-webui-fixtureserver -config condor_config -fixture fixture.json
//
// The fixture is {"jobs": [ad, ...], "history": [ad, ...]}, each ad in old
// ClassAd syntax (expressions such as time() - 3600 are evaluated).
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/PelicanPlatform/classad/classad"

	"github.com/bbockelm/htcondor-iri/api"
	"github.com/bbockelm/htcondor-iri/auth"
	"github.com/bbockelm/htcondor-iri/backend/status"
	"github.com/bbockelm/htcondor-iri/identity"
	"github.com/bbockelm/htcondor-iri/internal/admin"
	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/internal/metrics"
	"github.com/bbockelm/htcondor-iri/iri"
	"github.com/bbockelm/htcondor-iri/principal"
	"github.com/bbockelm/htcondor-iri/store"
	"github.com/bbockelm/htcondor-iri/test/webui/fakecompute"
	"github.com/bbockelm/htcondor-iri/webui"
)

type fixture map[string][]string

// mirror is the fixture's ads and the fake compute's jobs.
type mirror struct {
	fx      fixture
	compute *fakecompute.Compute
}

// Query answers with every ad of the table, whatever the constraint.
func (m mirror) Query(_ context.Context, table, _ string, _ []string, _ int) ([]*classad.ClassAd, error) {
	texts := append(m.compute.Ads(table), m.fx[table]...)
	out := make([]*classad.ClassAd, 0, len(texts))
	for _, text := range texts {
		ad, err := classad.ParseOld(text)
		if err != nil {
			return nil, fmt.Errorf("fixture %s: %w", table, err)
		}
		out = append(out, ad)
	}
	return out, nil
}

func main() {
	cfgFile := flag.String("config", "", "HTCondor configuration file with the IRI_* knobs")
	fixFile := flag.String("fixture", "", "fixture of job ads")
	flag.Parse()
	if err := run(*cfgFile, *fixFile); err != nil {
		fmt.Fprintln(os.Stderr, "iri-webui-fixtureserver:", err)
		os.Exit(1)
	}
}

func run(cfgFile, fixFile string) error {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	cfg, err := config.LoadFile(cfgFile)
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(fixFile)
	if err != nil {
		return err
	}
	var fx fixture
	if err := json.Unmarshal(raw, &fx); err != nil {
		return fmt.Errorf("%s: %w", fixFile, err)
	}
	// Identity links in memory, as with IRI_STATUS_STORE = memory; the
	// providers with LINKS = true map tokens through them.
	links := identity.NewStore(store.NewMemory(), -1, nil)
	chain, err := auth.FromConfig(cfg.Param, auth.WithLogger(log), auth.WithLinks(links))
	if err != nil {
		return err
	}
	// Incidents, events, the mode and the overrides in memory, as
	// IRI_STATUS_STORE = memory keeps them, with the admin operations.
	db := store.New(store.NewMemory())
	start := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	end := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := db.PutIncident(context.Background(), store.Incident{
		ID: "fixture-incident", Name: "Scheduled maintenance", Description: "The schedd was restarted.", Start: start, End: &end,
		Status: api.Down, Type: api.Planned, Resolution: api.ResolutionCompleted, LastModified: end,
	}); err != nil {
		return err
	}
	st, err := status.New(status.Options{Store: db, Logger: log})
	if err != nil {
		return err
	}
	var resources []admin.Resource
	for _, r := range cfg.Resources() {
		resources = append(resources, admin.Resource{ID: r.ID, Name: r.Name, Kind: r.Kind})
	}
	// The linking rules over them; no account directory.
	linker := identity.NewLinker(identity.LinkerOptions{
		Store:    links,
		Reserved: chain.Reserved,
		Enabled: func(p string) (string, bool) {
			ls, ok := chain.LinkSettings(p)
			return ls.Issuer, ok && ls.Enabled
		},
	})
	linkable := func() map[string]string {
		out := map[string]string{}
		for _, ls := range chain.Linkable() {
			out[ls.Provider] = ls.Issuer
		}
		return out
	}
	adm, err := admin.New(admin.Options{Store: db, Resources: resources, OnChange: st.Invalidate, Logger: log,
		Identities: &admin.Identities{Linker: linker, Providers: linkable}})
	if err != nil {
		return err
	}

	o, err := webui.FromConfig(cfg, chain)
	if err != nil {
		return err
	}
	compute := fakecompute.New(1000)
	o.Mirror = mirror{fx: fx, compute: compute}
	o.Watcher = &watcher{compute: compute}
	o.Status = st
	o.Health = func(context.Context) []webui.Check {
		return []webui.Check{{Name: "schedd", Status: "up"}, {Name: "htcondordb", Status: "up", Detail: "fixture"}}
	}
	o.About.Version, o.About.Started = "fixture", time.Now()
	o.About.Schedd = func(context.Context) (string, string, error) {
		return "ap.webtest.test", "$CondorVersion: 25.0.0 2025-05-01 BuildID: fixture $", nil
	}
	o.About.JobQueue = func(context.Context) (webui.Freshness, error) {
		return webui.Freshness{
			Name: "htcondordb@ap.webtest.test", Address: "<127.0.0.1:9618?sock=htcondordb>", Schedd: "ap.webtest.test",
			JobQueueReported: true, CaughtUp: true, SecondsSinceSync: 2, LagReported: true,
			HistoryReported: true, HistorySecondsSinceSync: 5, HistoryLagReported: true,
		}, nil
	}
	o.Logger = log
	o.Linking.Linker = linker
	o.Linking.Providers = func() []webui.LinkProvider {
		var out []webui.LinkProvider
		for _, ls := range chain.Linkable() {
			if p, ok := chain.Prover(ls.Provider); ok {
				out = append(out, webui.LinkProvider{Settings: ls, Prover: p})
			}
		}
		return out
	}
	// Metrics as the server keeps them, with a week of hour counts from
	// two instances in an in-memory table.
	m := metrics.New(metrics.BuildInfo{Version: "fixture", Backend: "AP", Topology: "COLOCATED"})
	hours, err := fixtureHours(m, log)
	if err != nil {
		return err
	}
	o.Metrics, o.Hours = m, hours
	m.Probe("schedd", true, 12*time.Millisecond)
	m.Probe("htcondordb", true, 3*time.Millisecond)
	web, err := webui.New(o)
	if err != nil {
		return err
	}
	api := iri.New(iri.Deps{
		Catalog:        cfg.Catalog(time.Now()),
		PublicURL:      cfg.PublicURL,
		Authenticators: []principal.Authenticator{web.SessionTokens(), chain},
		Status:         st,
		Compute:        compute,
		Account:        fakecompute.Account{},
		Extensions:     adm.Extensions(),
		Admins:         func(p principal.Principal) bool { return admin.IsAdmin(cfg.Admins, p) },
		WriteGate:      adm.WriteGate,
		Logger:         log,
	})
	m.SetWebGauges(web.ActiveSessions, web.ActiveStreams)
	srv := &http.Server{Addr: cfg.Listen, Handler: m.Instrument(web.Mount(api)), ReadHeaderTimeout: 10 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	log.Info("listening", "address", cfg.Listen, "pages", webui.DistFS() != nil)
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
		return srv.Shutdown(context.Background())
	}
}

// fixtureHours is a persister over an in-memory table holding the last
// week's hour counts of two server instances: a daily pattern of
// requests, with a few errors and refusals.
func fixtureHours(m *metrics.Metrics, log *slog.Logger) (*metrics.Persister, error) {
	db := store.NewMemory()
	rows := map[string]string{}
	now := time.Now().Unix() / 3600 * 3600
	for i := int64(0); i < 7*24; i++ {
		h := now - i*3600
		hourOfDay := (h / 3600) % 24
		for n, inst := range []string{"iri-a:8443", "iri-b:8443"} {
			load := float64(40 + 30*((hourOfDay+int64(n)*3)%12))
			b := metrics.Bucket{
				Hour: h, Requests: load, ClientErrors: float64(int(load) % 7), ServerErrors: float64((h / 3600) % 5 / 4),
				AuthRefused: float64(hourOfDay % 3), RateLimited: float64((h / 3600 % 17) / 15 * 4),
				JobsSubmitted: float64(int(load) / 20), TasksSubmitted: float64(int(load) / 10), Logins: float64(hourOfDay % 2),
				TokensMinted: float64(int(load) / 15),
			}
			k, text := metrics.HourRow(inst, b)
			rows[k] = text
		}
	}
	if err := db.Put(context.Background(), metrics.Table, rows); err != nil {
		return nil, err
	}
	p := m.NewPersister(metrics.PersistOptions{DB: db, Instance: "fixture", Logger: log})
	if err := p.Load(context.Background()); err != nil {
		return nil, err
	}
	// alice moved a few files through the API.
	m.Transfer("alice", true, 3<<20)
	m.Transfer("alice", true, 640<<10)
	m.Transfer("alice", false, 12<<20)
	return p, nil
}

// watcher streams the fake compute backend's job ads as the mirror's
// watch would: it looks at them every 200 ms and sends what changed. (The
// fixture's own ads never change.)
type watcher struct{ compute *fakecompute.Compute }

func (w *watcher) Watch(ctx context.Context, table string) (<-chan webui.WatchEvent, func(), error) {
	wctx, cancel := context.WithCancel(ctx)
	out := make(chan webui.WatchEvent, 64)
	go func() {
		defer close(out)
		last := map[string]string{}
		t := time.NewTicker(200 * time.Millisecond)
		defer t.Stop()
		for {
			now := map[string]string{}
			for _, text := range w.compute.Ads(table) {
				ad, err := classad.ParseOld(text)
				if err != nil {
					continue
				}
				c, _ := ad.EvaluateAttrInt("ClusterId")
				now[fmt.Sprint(c)] = text
			}
			var evs []webui.WatchEvent
			for k, text := range now {
				if last[k] != text {
					evs = append(evs, webui.WatchEvent{Kind: 0, Key: k, AdText: text})
				}
			}
			for k := range last {
				if _, ok := now[k]; !ok {
					evs = append(evs, webui.WatchEvent{Kind: 1, Key: k})
				}
			}
			last = now
			for _, e := range evs {
				select {
				case out <- e:
				case <-wctx.Done():
					return
				}
			}
			select {
			case <-wctx.Done():
				return
			case <-t.C:
			}
		}
	}()
	return out, cancel, nil
}
