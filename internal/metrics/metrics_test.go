package metrics

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"

	"github.com/bbockelm/htcondor-iri/api"
	"github.com/bbockelm/htcondor-iri/internal/opname"
	"github.com/bbockelm/htcondor-iri/internal/ratelimit"
	"github.com/bbockelm/htcondor-iri/iri"
	"github.com/bbockelm/htcondor-iri/principal"
	"github.com/bbockelm/htcondor-iri/store"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

// clock is a settable time.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func newAt(c *clock) *Metrics {
	m := New(BuildInfo{Version: "test", Backend: "AP", Topology: "COLOCATED"})
	m.now = c.now
	m.SetResources([]string{"pool", "home"})
	return m
}

// served is the value /metrics serves for one series.
func served(m *Metrics, name string, kv ...string) float64 {
	return m.Served().Sum(Namespace+"_"+name, kv...)
}

// scrape is /metrics's text.
func scrape(t *testing.T, h http.Handler, hdr ...string) (int, string) {
	t.Helper()
	req := httptest.NewRequest("GET", Path, nil)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

type fakeCompute struct {
	iri.Compute
	err error
}

func (f fakeCompute) Submit(context.Context, principal.Principal, string, api.JobSpec, string) (iri.JobResult, error) {
	return iri.JobResult{}, f.err
}

func (f fakeCompute) Cancel(context.Context, principal.Principal, string, string) error { return f.err }

type fakeTasks struct{ iri.Tasks }

func (fakeTasks) Submit(context.Context, principal.Principal, string, iri.FilesystemOp, any) (string, error) {
	return "1.0-x", nil
}

type fakeCreds struct{ tok string }

func (f *fakeCreds) UserToken(context.Context, string) (string, error) { return f.tok, nil }
func (f *fakeCreds) ServiceToken(context.Context) (string, error)      { return "svc", nil }

// TestCounters: each event counts in its own series.
func TestCounters(t *testing.T) {
	m := newAt(&clock{t: time.Unix(1700000000, 0)})
	m.Request("launchJob", 201, 30*time.Millisecond, false)
	m.Request("launchJob", 500, time.Second, false)
	m.Request("web /web/api/events", 200, time.Hour, true)
	m.Request("", 404, 0, false)
	m.Auth("cilogon", AuthAccepted, "")
	m.Auth("", AuthRefused, "expired")
	m.Login("ok")
	m.Login("denied")
	m.TokenMinted(TokenWebSession, nil)

	c := m.Compute(fakeCompute{})
	_, _ = c.Submit(context.Background(), principal.Principal{}, "pool", api.JobSpec{}, "")
	_ = c.Cancel(context.Background(), principal.Principal{}, "pool", "1.0")
	refused := m.Compute(fakeCompute{err: iri.NewError(422, "bad")})
	_, _ = refused.Submit(context.Background(), principal.Principal{}, "pool", api.JobSpec{}, "")
	busy := m.Compute(fakeCompute{err: &ratelimit.BusyError{Target: "schedd"}})
	_, _ = busy.Submit(context.Background(), principal.Principal{}, "pool", api.JobSpec{}, "")
	_, _ = m.Tasks(fakeTasks{}).Submit(context.Background(), principal.Principal{}, "home", iri.OpLs, nil)

	creds := &fakeCreds{tok: "a"}
	wrapped := m.Credentials(creds, TokenIDToken)
	for _, tok := range []string{"a", "a", "b"} {
		creds.tok = tok
		_, _ = wrapped.UserToken(context.Background(), "alice")
	}
	_, _ = wrapped.ServiceToken(context.Background())

	m.ReconcilePass(time.Second, 10, 4, 0, nil)
	m.ReconcilePass(time.Second, 0, 0, 0, errors.New("down"))
	m.Probe("schedd", true, 20*time.Millisecond)

	want := []struct {
		name string
		kv   []string
		v    float64
	}{
		{"http_requests_total", []string{"operation", "launchJob", "code", "201"}, 1},
		{"http_requests_total", []string{"operation", "launchJob", "code", "500"}, 1},
		{"http_requests_total", []string{"operation", "unrouted", "code", "404"}, 1},
		{"http_requests_total", nil, 4},
		{"auth_total", []string{"provider", "cilogon", "outcome", "accepted", "reason", "ok"}, 1},
		{"auth_total", []string{"provider", "none", "outcome", "refused", "reason", "expired"}, 1},
		{"web_logins_total", []string{"outcome", "ok"}, 1},
		{"web_logins_total", []string{"outcome", "denied"}, 1},
		{"tokens_minted_total", []string{"kind", "web_session"}, 1},
		{"tokens_minted_total", []string{"kind", "idtoken"}, 2},
		{"jobs_total", []string{"resource", "pool", "action", "submit", "outcome", "ok"}, 1},
		{"jobs_total", []string{"resource", "pool", "action", "submit", "outcome", "refused"}, 1},
		{"jobs_total", []string{"resource", "pool", "action", "submit", "outcome", "busy"}, 1},
		{"jobs_total", []string{"resource", "pool", "action", "cancel", "outcome", "ok"}, 1},
		{"tasks_total", []string{"operation", "ls", "outcome", "ok"}, 1},
		{"allocation_reconcile_passes_total", []string{"outcome", "ok"}, 1},
		{"allocation_reconcile_passes_total", []string{"outcome", "error"}, 1},
		{"allocation_jobs_charged_total", nil, 4},
		{"backend_up", []string{"backend", "schedd"}, 1},
		{"build_info", []string{"version", "test"}, 1},
	}
	for _, w := range want {
		if got := served(m, w.name, w.kv...); got != w.v {
			t.Errorf("%s %v = %v, want %v", w.name, w.kv, got, w.v)
		}
	}
	// The stream is counted, not timed.
	var timed float64
	for _, f := range m.gatherRaw() {
		if f.GetName() == Namespace+"_http_request_duration_seconds" {
			for _, mt := range f.GetMetric() {
				timed += float64(mt.GetHistogram().GetSampleCount())
			}
		}
	}
	if timed != 3 {
		t.Errorf("%v requests timed, want 3", timed)
	}
	if r := m.Recent(5); r.Requests != 4 || r.ServerErrors != 1 || r.ClientErrors != 1 {
		t.Errorf("recent %+v", r)
	}
	if p := m.Probes()["schedd"]; !p.Up || p.Seconds != 0.02 || p.At != 1700000000 {
		t.Errorf("probe %+v", p)
	}
	if len(want) != 20 {
		t.Fatalf("%d series checked", len(want))
	}
}

// TestLabelsBounded: values a client could vary end in "other" past
// each label's cap.
func TestLabelsBounded(t *testing.T) {
	m := New(BuildInfo{})
	for i := range 1000 {
		m.Request(fmt.Sprintf("op%d", i), 200+i, 0, false)
		m.Job(fmt.Sprintf("res%d", i), ActionSubmit, nil, false)
		m.Auth(fmt.Sprintf("prov%d", i), AuthRefused, fmt.Sprintf("reason%d", i))
	}
	count := func(name string) (n int, other bool) {
		for _, f := range m.gatherRaw() {
			if f.GetName() != Namespace+"_"+name {
				continue
			}
			for _, mt := range f.GetMetric() {
				n++
				for _, lp := range mt.GetLabel() {
					other = other || lp.GetValue() == Other
				}
			}
		}
		return n, other
	}
	for name, limit := range map[string]int{
		// Operations past the cap, times the status codes 200-599 plus
		// "other".
		"http_requests_total": maxOperations*401 + 1,
		"jobs_total":          1, // no configured resource among them
		"auth_total":          maxProviders + 1,
	} {
		n, other := count(name)
		if n > limit || !other {
			t.Errorf("%s: %d series (at most %d), other used: %v", name, n, limit, other)
		}
	}
	if n, _ := count("http_request_duration_seconds"); n != maxOperations+1 {
		t.Errorf("histogram series %d, want %d", n, maxOperations+1)
	}
	if statusLabel(42) != Other || statusLabel(999) != Other || statusLabel(204) != "204" {
		t.Error("status labels")
	}
}

// TestPersistRoundTrip: the totals survive a clean restart in /metrics,
// a crash restart in the stored totals only.
func TestPersistRoundTrip(t *testing.T) {
	ctx := context.Background()
	db := store.NewMemory()
	c := &clock{t: time.Unix(1700000000, 0)}
	start := func() (*Metrics, *Persister) {
		m := newAt(c)
		p := m.NewPersister(PersistOptions{DB: db, Instance: "a", Logger: quiet})
		if err := p.Load(ctx); err != nil {
			t.Fatal(err)
		}
		return m, p
	}
	m1, p1 := start()
	for range 5 {
		m1.Request("getJobs", 200, 0, false)
	}
	m1.Job("pool", ActionSubmit, nil, false)
	if err := p1.Save(ctx, true); err != nil {
		t.Fatal(err)
	}

	// A clean restart: the served counters go on from 5.
	m2, p2 := start()
	if got := served(m2, "http_requests_total"); got != 5 {
		t.Fatalf("after a clean restart /metrics serves %v requests, want 5", got)
	}
	if got := served(m2, "jobs_total", "action", "submit"); got != 1 {
		t.Errorf("a series this process has not counted yet: %v, want 1", got)
	}
	_, text := scrape(t, m2.Handler())
	if !strings.Contains(text, `iri_jobs_total{action="submit",outcome="ok",resource="pool"} 1`) {
		t.Errorf("/metrics lacks the stored series:\n%s", text)
	}
	m2.Request("getJobs", 200, 0, false)
	if got := served(m2, "http_requests_total"); got != 6 {
		t.Errorf("served %v, want 6", got)
	}
	// Not a clean stop this time.
	if err := p2.Save(ctx, false); err != nil {
		t.Fatal(err)
	}

	// After a crash /metrics starts from zero; the stored totals go on.
	m3, p3 := start()
	if got := served(m3, "http_requests_total"); got != 0 {
		t.Errorf("after a crash /metrics serves %v, want 0", got)
	}
	m3.Request("getJobs", 200, 0, false)
	if err := p3.Save(ctx, true); err != nil {
		t.Fatal(err)
	}
	// /metrics goes on from what the last process served; the lifetime
	// total goes on from all of them.
	m4, _ := start()
	if got := served(m4, "http_requests_total"); got != 1 {
		t.Errorf("after a clean stop /metrics serves %v, want the 1 last served", got)
	}
	if got := storedTotal(t, db, "a", "Counters", "iri_http_requests_total"); got != 7 {
		t.Errorf("stored lifetime total %v, want 7", got)
	}
}

// storedTotal sums family name in attr (Counters or Served) of
// instance's totals row.
func storedTotal(t *testing.T, db *store.Memory, instance, attr, name string) float64 {
	t.Helper()
	rows, err := db.Query(context.Background(), Table, fmt.Sprintf("Kind == \"totals\" && Instance == %q", instance), 1)
	if err != nil || len(rows) != 1 {
		t.Fatalf("totals row of %s: %v %d", instance, err, len(rows))
	}
	ad, err := parseAd(rows[0])
	if err != nil {
		t.Fatal(err)
	}
	js, _ := ad.EvaluateAttrString(attr)
	var list []series
	if err := json.Unmarshal([]byte(js), &list); err != nil {
		t.Fatal(err)
	}
	var total float64
	for _, s := range list {
		if s.Name == name {
			total += s.Value
		}
	}
	return total
}

// TestLateLoad: totals read after /metrics has answered are stored on,
// but not added to what it serves (that would read as a jump).
func TestLateLoad(t *testing.T) {
	ctx := context.Background()
	db := store.NewMemory()
	c := &clock{t: time.Unix(1700000000, 0)}
	m1 := newAt(c)
	p1 := m1.NewPersister(PersistOptions{DB: db, Instance: "a", Logger: quiet})
	_ = p1.Load(ctx)
	m1.Request("x", 200, 0, false)
	_ = p1.Save(ctx, true)

	m2 := newAt(c)
	p2 := m2.NewPersister(PersistOptions{DB: db, Instance: "a", Logger: quiet})
	if got := served(m2, "http_requests_total"); got != 0 {
		t.Fatal(got)
	}
	_ = p2.Load(ctx)
	if got := served(m2, "http_requests_total"); got != 0 {
		t.Errorf("late load changed /metrics to %v", got)
	}
	m2.Request("x", 200, 0, false)
	_ = p2.Save(ctx, true)
	m3 := newAt(c)
	p3 := m3.NewPersister(PersistOptions{DB: db, Instance: "a", Logger: quiet})
	_ = p3.Load(ctx)
	if got := served(m3, "http_requests_total"); got != 1 {
		t.Errorf("after the late-loaded process /metrics serves %v, want the 1 it served", got)
	}
	if got := storedTotal(t, db, "a", "Counters", "iri_http_requests_total"); got != 2 {
		t.Errorf("stored lifetime total %v, want 2", got)
	}
}

// TestTwoInstances: servers sharing the table keep their own totals; the
// hour counts add up without counting anything twice.
func TestTwoInstances(t *testing.T) {
	ctx := context.Background()
	db := store.NewMemory()
	c := &clock{t: time.Unix(1700000000, 0)}
	ma, mb := newAt(c), newAt(c)
	pa := ma.NewPersister(PersistOptions{DB: db, Instance: "host-a:8443", Logger: quiet})
	pb := mb.NewPersister(PersistOptions{DB: db, Instance: "host-b:8443", Logger: quiet})
	for _, p := range []*Persister{pa, pb} {
		if err := p.Load(ctx); err != nil {
			t.Fatal(err)
		}
	}
	for range 3 {
		ma.Request("x", 200, 0, false)
	}
	for range 4 {
		mb.Request("x", 500, 0, false)
	}
	for range 2 {
		// Two writes each: nothing is added twice.
		if err := pa.Save(ctx, false); err != nil {
			t.Fatal(err)
		}
		if err := pb.Save(ctx, true); err != nil {
			t.Fatal(err)
		}
	}
	hours, err := pa.Hours(ctx, c.now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(hours) != 1 || hours[0].Requests != 7 || hours[0].ServerErrors != 4 {
		t.Errorf("hours %+v", hours)
	}
	inst, err := pa.Instances(ctx)
	if err != nil || len(inst) != 2 || inst[0].Instance != "host-a:8443" || !inst[0].Running || inst[1].Running {
		t.Errorf("instances %+v %v", inst, err)
	}
	mb2 := newAt(c)
	pb2 := mb2.NewPersister(PersistOptions{DB: db, Instance: "host-b:8443", Logger: quiet})
	if err := pb2.Load(ctx); err != nil {
		t.Fatal(err)
	}
	if got := served(mb2, "http_requests_total"); got != 4 {
		t.Errorf("instance b continues from %v, want its own 4", got)
	}
}

// TestHourBuckets: counts fall in the hour they were written in; a
// restarted instance continues its hour; hours past the retention go.
func TestHourBuckets(t *testing.T) {
	ctx := context.Background()
	db := store.NewMemory()
	c := &clock{t: time.Unix(1700000000/3600*3600+10, 0)}
	h0 := hourOf(c.now())
	m := newAt(c)
	p := m.NewPersister(PersistOptions{DB: db, Instance: "a", Retention: 48 * time.Hour, Logger: quiet})
	_ = p.Load(ctx)
	m.Request("x", 200, 0, false)
	m.Job("pool", ActionSubmit, nil, false)
	_ = p.Save(ctx, false)
	c.add(time.Hour)
	m.Request("x", 429, 0, false)
	m.Request("x", 200, 0, false)
	_ = p.Save(ctx, true)

	// A restart within the second hour adds to it.
	m2 := newAt(c)
	p2 := m2.NewPersister(PersistOptions{DB: db, Instance: "a", Retention: 48 * time.Hour, Logger: quiet})
	_ = p2.Load(ctx)
	m2.Request("x", 200, 0, false)
	_ = p2.Save(ctx, false)
	hours, err := p2.Hours(ctx, time.Unix(h0, 0))
	if err != nil {
		t.Fatal(err)
	}
	if len(hours) != 2 || hours[0].Hour != h0 || hours[0].Requests != 1 || hours[0].JobsSubmitted != 1 ||
		hours[1].Requests != 3 || hours[1].ClientErrors != 1 {
		t.Fatalf("hours %+v", hours)
	}

	// Three days on, the first two hours are past the retention.
	c.add(72 * time.Hour)
	m2.Request("x", 200, 0, false)
	_ = p2.Save(ctx, false)
	if keys := db.Keys(Table); len(keys) != 2 {
		t.Errorf("rows after retention: %v", keys)
	}
}

// fakeHistory serves history ads in EnteredHistoryTime order.
type fakeHistory struct {
	mu  sync.Mutex
	ads []*classad.ClassAd
}

// Ascending evaluates constraint against every ad and returns the matches
// with the smallest EnteredHistoryTime, smallest first, as htcondordb's
// TopK does.
func (f *fakeHistory) Ascending(_ context.Context, _, constraint string, _ []string, _ string, limit int) ([]*classad.ClassAd, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	expr, err := classad.ParseExpr(constraint)
	if err != nil {
		return nil, err
	}
	var out []*classad.ClassAd
	for _, ad := range f.ads {
		if b, err := expr.Eval(ad).BoolValue(); err == nil && b {
			out = append(out, ad)
		}
	}
	slices.SortStableFunc(out, func(a, b *classad.ClassAd) int {
		x, _ := a.EvaluateAttrInt(historyOrderAttr)
		y, _ := b.EvaluateAttrInt(historyOrderAttr)
		return cmp.Compare(x, y)
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (f *fakeHistory) add(text string) {
	ad, err := classad.ParseOld(text)
	if err != nil {
		panic(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ads = append(f.ads, ad)
}

// historyAd is a history record; an IriJob or IriTask ad gets the other
// attributes the server sets on its jobs and tasks.
func historyAd(id string, t int64, status, exit int, extra string) string {
	if strings.Contains(extra, "IriJob = true") {
		extra += "\nIriJobSpec = \"e30=\"\nIriRequestHash = \"h\""
	}
	if strings.Contains(extra, "IriTask = true") {
		extra += "\nIriTaskNonce = \"0123456789abcdef0123456789abcdef\""
	}
	return rawHistoryAd(id, t, status, exit, extra)
}

func rawHistoryAd(id string, t int64, status, exit int, extra string) string {
	return fmt.Sprintf("GlobalJobId = %q\nClusterId = 1\nProcId = 0\nEnteredHistoryTime = %d\nJobStatus = %d\nExitCode = %d\n%s",
		id, t, status, exit, extra)
}

// TestFollower: the API's jobs and tasks are counted once as they enter
// the history, across a restart.
func TestFollower(t *testing.T) {
	ctx := context.Background()
	db := store.NewMemory()
	c := &clock{t: time.Unix(1700000000, 0)}
	h := &fakeHistory{}
	h.add(historyAd("old", 1699990000, 4, 0, "IriJob = true"))    // before the server first ran
	h.add(historyAd("recent", 1699999900, 4, 0, "IriJob = true")) // just before
	m := newAt(c)
	p := m.NewPersister(PersistOptions{DB: db, Instance: "a", History: h, Logger: quiet})
	_ = p.Load(ctx)
	p.Tick(ctx) // the first read sets the watermark at now

	h.add(historyAd("j1", 1700000010, 4, 0, `IriJob = true
IriResource = "pool"
RemoteWallClockTime = 100
RequestCpus = 2`))
	h.add(historyAd("j2", 1700000020, 4, 1, `IriJob = true
IriResource = "pool"`))
	h.add(historyAd("j3", 1700000030, 3, 0, `IriJob = true
IriResource = "pool"`))
	h.add(historyAd("t1", 1700000040, 4, 0, `IriTask = true
IriTaskOp = "ls"`))
	h.add(historyAd("other", 1700000050, 4, 0, "Owner = \"x\"")) // not an API job
	h.add(historyAd("routed", 1700000060, 4, 0, "IriJob = true\nRoutedFromJobId = \"1.0\""))
	p.Tick(ctx)
	p.Tick(ctx) // read again: nothing twice
	check := func(m *Metrics) {
		t.Helper()
		for _, w := range []struct {
			name string
			kv   []string
			v    float64
		}{
			{"jobs_finished_total", []string{"outcome", "completed"}, 1},
			{"jobs_finished_total", []string{"outcome", "failed"}, 1},
			{"jobs_finished_total", []string{"outcome", "canceled"}, 1},
			{"jobs_core_seconds_total", []string{"resource", "pool"}, 200},
			{"tasks_finished_total", []string{"operation", "ls", "outcome", "completed"}, 1},
		} {
			if got := served(m, w.name, w.kv...); got != w.v {
				t.Errorf("%s %v = %v, want %v", w.name, w.kv, got, w.v)
			}
		}
	}
	check(m)
	_ = p.Save(ctx, true)

	// Restarted, it goes on from its watermark: the same records are not
	// counted again, a new one is.
	m2 := newAt(c)
	p2 := m2.NewPersister(PersistOptions{DB: db, Instance: "a", History: h, Logger: quiet})
	_ = p2.Load(ctx)
	p2.Tick(ctx)
	check(m2)
	h.add(historyAd("j4", 1700000070, 4, 0, `IriJob = true
IriResource = "pool"`))
	p2.Tick(ctx)
	if got := served(m2, "jobs_finished_total", "outcome", "completed"); got != 2 {
		t.Errorf("completed after the restart: %v, want 2", got)
	}
}

// TestProtected: on the API's listener /metrics needs the token file's
// token or an administrator's token.
func TestProtected(t *testing.T) {
	m := New(BuildInfo{})
	auth := principal.Authenticator(authFunc(func(_ context.Context, tok string) (principal.Principal, error) {
		switch tok {
		case "ops-token":
			return principal.Principal{LocalUser: "ops"}, nil
		case "sleepy-token":
			return principal.Principal{LocalUser: "sleepy"}, nil
		case "alice-token":
			return principal.Principal{LocalUser: "alice"}, nil
		}
		return principal.Principal{}, errors.New("no")
	}))
	h := m.Protected(Access{Token: "scrape-secret-0123456789", Authenticators: []principal.Authenticator{auth},
		IsAdmin: func(p principal.Principal) bool {
			return (p.LocalUser == "ops" || p.LocalUser == "sleepy") && p.TestKey == ""
		},
		AccountCheck: func(_ context.Context, p principal.Principal) (int, string) {
			if p.LocalUser == "sleepy" {
				return http.StatusForbidden, "suspended"
			}
			return 0, ""
		}})
	cases := []struct {
		hdr  string
		code int
	}{
		{"", 401},
		{"Basic x", 401},
		{"Bearer wrong", 401},
		{"Bearer alice-token", 403},
		{"Bearer ops-token", 200},
		{"Bearer sleepy-token", 403},
		{"Bearer scrape-secret-0123456789", 200},
	}
	for _, c := range cases {
		code, body := scrape(t, h, "Authorization", c.hdr)
		if code != c.code {
			t.Errorf("%q: %d, want %d", c.hdr, code, c.code)
		}
		if code == 200 && !strings.Contains(body, "iri_build_info") {
			t.Errorf("%q: no metrics in %q", c.hdr, body[:min(len(body), 200)])
		}
	}
	if code, _ := scrape(t, m.Handler()); code != 200 {
		t.Errorf("open handler: %d", code)
	}
	ctx, slot := opname.With(context.Background())
	req := httptest.NewRequestWithContext(ctx, "GET", Path, nil)
	m.Handler().ServeHTTP(httptest.NewRecorder(), req)
	if slot.Name() != "metrics" {
		t.Errorf("operation %q", slot.Name())
	}
	if len(cases) != 7 {
		t.Fatal(len(cases))
	}
}

type authFunc func(context.Context, string) (principal.Principal, error)

func (f authFunc) Authenticate(ctx context.Context, tok string) (principal.Principal, error) {
	return f(ctx, tok)
}

// TestRateLimitCounters: the limits' own counters are exported, not
// counted again.
func TestRateLimitCounters(t *testing.T) {
	m := New(BuildInfo{})
	in := ratelimit.NewIncoming(ratelimit.IncomingConfig{Global: ratelimit.Rate{PerSecond: 0.001, Burst: 1}})
	g := ratelimit.NewGate(ratelimit.GateConfig{Name: "schedd", Concurrency: 1})
	m.SetLimits(in, g)
	for range 3 {
		if r, ref := in.Begin("192.0.2.1:1", false, ratelimit.NoCredential); ref == nil {
			r.End(200)
		}
	}
	done, err := g.Enter(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	done()
	if got := served(m, "ratelimit_refused_total", "reason", "global"); got != 2 {
		t.Errorf("refused %v, want 2", got)
	}
	if got := served(m, "outgoing_calls_total", "target", "schedd"); got != 1 {
		t.Errorf("calls %v, want 1", got)
	}
}

// TestHoursInMemory: without htcondordb the hours are this process's, up
// to the moment they are read.
func TestHoursInMemory(t *testing.T) {
	c := &clock{t: time.Unix(1700000000, 0)}
	m := newAt(c)
	p := m.NewPersister(PersistOptions{Instance: "a", Logger: quiet})
	if err := p.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	m.Request("x", 200, 0, false)
	m.Request("x", 503, 0, false)
	hours, err := p.Hours(context.Background(), c.now().Add(-time.Hour))
	if err != nil || len(hours) != 1 || hours[0].Requests != 2 || hours[0].ServerErrors != 1 {
		t.Fatalf("hours %+v %v", hours, err)
	}
	p.Tick(context.Background())
	m.Request("x", 200, 0, false)
	if hours, _ := p.Hours(context.Background(), c.now().Add(-time.Hour)); len(hours) != 1 || hours[0].Requests != 3 {
		t.Errorf("after a tick: %+v", hours)
	}
}
