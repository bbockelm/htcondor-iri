package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	htcconfig "github.com/htcondor/golang-htcondor/config"

	htcacct "github.com/bbockelm/htcondor-iri/account/htcondor"
	"github.com/bbockelm/htcondor-iri/backend/apcompute"
	"github.com/bbockelm/htcondor-iri/backend/cecompute"
	"github.com/bbockelm/htcondor-iri/backend/tasks"
	"github.com/bbockelm/htcondor-iri/condor"
	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/internal/ratelimit"
	"github.com/bbockelm/htcondor-iri/store"
)

type fakeCreds struct{}

func (fakeCreds) UserToken(_ context.Context, u string) (string, error) { return "tok-" + u, nil }
func (fakeCreds) ServiceToken(context.Context) (string, error)          { return "tok-svc", nil }

func TestLimitsConfig(t *testing.T) {
	cfg, err := config.FromParams(params{
		"IRI_FACILITY_NAME": "Test", "IRI_FACILITY_SHORT_NAME": "test",
		"IRI_RATE_LIMIT_SCHEDD_CONCURRENCY": "1", "IRI_RATE_LIMIT_QUEUE_TIMEOUT": "3",
		"IRI_RATE_LIMIT_CLIENT_RATE": "0",
	})
	if err != nil {
		t.Fatal(err)
	}
	l := cfg.Limits
	if l.Schedd.Concurrency != 1 || l.Schedd.Rate != config.DefaultSchedd.Rate || l.QueueTimeout != 3*time.Second {
		t.Errorf("schedd %+v, timeout %v", l.Schedd, l.QueueTimeout)
	}
	if l.Client.PerSecond != 0 || l.Client.Burst != config.DefaultClient.Burst {
		t.Errorf("client %+v, want off", l.Client)
	}
	if l.Global != config.DefaultGlobal || l.HTCondorDB != config.DefaultHTCondorDB || l.InFlight != config.DefaultInFlight {
		t.Errorf("defaults not kept: %+v", l)
	}
	_, err = config.FromParams(params{
		"IRI_FACILITY_NAME": "Test", "IRI_FACILITY_SHORT_NAME": "test",
		"IRI_RATE_LIMIT_WRITE_RATE": "-1", "IRI_RATE_LIMIT_WRITE_BURST": "0", "IRI_RATE_LIMIT_IN_FLIGHT": "x",
	})
	var ce *config.Error
	if !errors.As(err, &ce) || len(ce.Problems) != 3 {
		t.Fatalf("err %v, want three problems", err)
	}
}

// TestBackendsEnterTheGates holds every slot of the schedd and htcondordb
// gates and calls each backend adapter: each must answer busy, which
// shows it waited on its gate before any connection (the addresses
// answer nothing).
func TestBackendsEnterTheGates(t *testing.T) {
	hc, err := htcconfig.NewFromReader(strings.NewReader("SEC_CLIENT_AUTHENTICATION_METHODS = IDTOKENS\n"))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.FromParams(params{
		"IRI_FACILITY_NAME": "Test", "IRI_FACILITY_SHORT_NAME": "test",
		"IRI_RATE_LIMIT_SCHEDD_CONCURRENCY": "1", "IRI_RATE_LIMIT_HTCONDORDB_CONCURRENCY": "1",
	})
	if err != nil {
		t.Fatal(err)
	}
	lim := buildLimits(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	// A wait that always times out: the slots are held for the whole test.
	short := func(name string) *ratelimit.Gate {
		return ratelimit.NewGate(ratelimit.GateConfig{Name: name, Concurrency: 1, MaxWait: 10 * time.Millisecond, Logger: slog.New(slog.DiscardHandler)})
	}
	lim.schedd, lim.db = short("schedd"), short("htcondordb")
	c, err := condor.New(condor.Options{Config: hc, Credentials: fakeCreds{},
		ScheddAddress: "<127.0.0.1:1>", HTCondorDBAddress: "<127.0.0.1:1>"})
	if err != nil {
		t.Fatal(err)
	}
	conn := &conditionalConn{c: c}
	lim.attach(conn)
	ctx := context.Background()
	for _, g := range []*ratelimit.Gate{lim.schedd, lim.db} {
		if _, err := g.Enter(ctx); err != nil {
			t.Fatal(err)
		}
	}

	apSchedd, apMirror := apcompute.FromConn(c)
	ceSchedd, ceMirror := cecompute.ConnSchedd{Conn: c}, cecompute.ConnMirror{Conn: c}
	queue := tasks.NewCondorQueue(c, slog.New(slog.DiscardHandler))
	st, err := incidentStore(c)
	if err != nil {
		t.Fatal(err)
	}
	acct := htcacct.LocatorMirror{Locator: c.Mirror(), Gate: c.MirrorGate()}
	db := store.Mirror{Locator: c.Mirror(), Gate: c.MirrorGate()}
	ignore := func(_ any, err error) error { return err }
	calls := []struct {
		name, target string
		call         func() error
	}{
		{"apcompute submit", "schedd", func() error { return ignore(apSchedd.Submit(ctx, "executable = /bin/true\nqueue\n")) }},
		{"apcompute query", "schedd", func() error { return ignore(apSchedd.Query(ctx, "true", nil, 1, false)) }},
		{"apcompute history", "schedd", func() error { return ignore(apSchedd.History(ctx, "true", nil, 1)) }},
		{"apcompute edit", "schedd", func() error { return apSchedd.Edit(ctx, 1, 0, map[string]string{"A": "1"}) }},
		{"apcompute act", "schedd", func() error { return ignore(apSchedd.Act(ctx, apcompute.ActRemove, "1.0", "r")) }},
		{"apcompute mirror", "htcondordb", func() error { return ignore(apMirror.Query(ctx, "jobs", "true", nil, 1)) }},
		{"cecompute submit", "schedd", func() error { return ignore(ceSchedd.Submit(ctx, "alice", classad.New())) }},
		{"cecompute query", "schedd", func() error { return ignore(ceSchedd.Query(ctx, "alice", "true", nil, 1)) }},
		{"cecompute remove", "schedd", func() error { return ceSchedd.Remove(ctx, "alice", []string{"1.0"}, "r") }},
		{"cecompute mirror", "htcondordb", func() error { return ignore(ceMirror.Query(ctx, "jobs", "true", nil, 1)) }},
		{"task submit", "schedd", func() error { return ignore(queue.Submit(ctx, "alice", "queue\n", nil)) }},
		{"task list (mirror)", "htcondordb", func() error { return ignore(queue.List(ctx, "alice", time.Now(), 1)) }},
		// Find reads the mirror first and, when that fails, the schedd.
		{"task find", "schedd", func() error { return ignore(queue.Find(ctx, "alice", 1, 0, "n")) }},
		{"task fetch", "schedd", func() error { return ignore(queue.Fetch(ctx, "alice", 1, 0, "f")) }},
		{"task edit", "schedd", func() error { return queue.Edit(ctx, "alice", 1, 0, map[string]string{"A": "1"}) }},
		{"task remove", "schedd", func() error { return queue.Remove(ctx, "alice", 1, 0, "r") }},
		{"incident store", "htcondordb", func() error { return ignore(st.Incidents(ctx)) }},
		{"store put", "htcondordb", func() error { return db.Put(ctx, "t", map[string]string{"k": "[a=1]"}) }},
		{"account mirror", "htcondordb", func() error { return ignore(acct.Query(ctx, "jobs", "true", nil, 1)) }},
		{"account mirror ascending", "htcondordb", func() error { return ignore(acct.Ascending(ctx, "history", "true", nil, "QDate", 1)) }},
		{"store sum", "htcondordb", func() error {
			_, _, err := db.Sum(ctx, "t", "true", []string{"A"})
			return err
		}},
		{"apcompute mirror newest", "htcondordb", func() error {
			n, ok := apMirror.(interface {
				Newest(context.Context, string, string, []string, string, int) ([]*classad.ClassAd, error)
			})
			if !ok {
				return errors.New("the apcompute mirror has no Newest")
			}
			return ignore(n.Newest(ctx, "history", "true", nil, "QDate", 1))
		}},
		{"allocation tables", "htcondordb", func() error {
			_, m, _ := allocationTables(cfg, c)
			return ignore(m.Ascending(ctx, "history", "true", nil, "QDate", 1))
		}},
		{"history log head", "htcondordb", func() error {
			_, _, l := allocationTables(cfg, c)
			return ignore(l.Head(ctx))
		}},
		{"history log read", "htcondordb", func() error {
			_, _, l := allocationTables(cfg, c)
			return ignore(l.Read(ctx, nil, 1))
		}},
	}
	checked := 0
	for _, tc := range calls {
		err := tc.call()
		var busy *ratelimit.BusyError
		if !errors.As(err, &busy) {
			t.Errorf("%s: %v, want busy (it did not wait on its gate first)", tc.name, err)
			continue
		}
		if busy.Target != tc.target {
			t.Errorf("%s: busy on the %s gate, want %s", tc.name, busy.Target, tc.target)
		}
		checked++
	}
	if checked != len(calls) || checked < 25 {
		t.Fatalf("checked %d of %d calls", checked, len(calls))
	}
	// Find was refused by both.
	if s := lim.schedd.Stats(); s.Busy != 13 {
		t.Errorf("schedd gate refused %d, want 13", s.Busy)
	}
	attrs := lim.attrs()
	if attrs["IriScheddCallsBusy"] != 13 || attrs["IriHTCondorDBCallsBusy"] != 13 {
		t.Errorf("attrs %v", attrs)
	}
}

// TestWebLoginPathsTakeTheLoginLimit: the browser's returns from an
// identity provider, to log in and to link an identity, are limited as
// login requests by address, and other web interface pages are not.
func TestWebLoginPathsTakeTheLoginLimit(t *testing.T) {
	cfg, err := config.FromParams(params{
		"IRI_FACILITY_NAME": "Test", "IRI_FACILITY_SHORT_NAME": "test",
		"IRI_RATE_LIMIT_LOGIN_RATE": "0.001", "IRI_RATE_LIMIT_LOGIN_BURST": "1",
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg.Web.Enable = true
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {})
	get := func(h http.Handler, path string) int {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.RemoteAddr = "192.0.2.1:1"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec.Code
	}
	log := slog.New(slog.DiscardHandler)
	for _, path := range []string{"/login", "/login/callback", "/link/callback"} {
		h := buildLimits(cfg, log).wrap(ok, cfg, nil, log)
		if code := get(h, path+"?code=c&state=s"); code != http.StatusOK {
			t.Errorf("%s first: %d", path, code)
		}
		if code := get(h, path+"?code=c&state=s"); code != http.StatusTooManyRequests {
			t.Errorf("%s past the login burst: %d, want 429", path, code)
		}
	}
	h := buildLimits(cfg, log).wrap(ok, cfg, nil, log)
	for range 3 {
		if code := get(h, "/link"); code != http.StatusOK {
			t.Errorf("a page refused by the login limit: %d", code)
		}
	}
}
