package metrics

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bbockelm/htcondor-iri/api"
	"github.com/bbockelm/htcondor-iri/iri"
	"github.com/bbockelm/htcondor-iri/principal"
	"github.com/bbockelm/htcondor-iri/store"
)

// TestFollowerOverlapFull: more records in the overlap than a page holds
// do not stop the follower.
func TestFollowerOverlapFull(t *testing.T) {
	ctx := context.Background()
	c := &clock{t: time.Unix(1700000000, 0)}
	h := &fakeHistory{}
	m := newAt(c)
	p := m.NewPersister(PersistOptions{DB: store.NewMemory(), Instance: "a", History: h, Logger: quiet})
	_ = p.Load(ctx)
	p.Tick(ctx)
	for i := range 1200 {
		h.add(historyAd(fmt.Sprintf("b%d", i), 1700000010+int64(i/12), 4, 0, "IriJob = true\nIriResource = \"pool\""))
	}
	p.Tick(ctx)
	for i := range 5 {
		h.add(historyAd(fmt.Sprintf("late%d", i), 1700000200+int64(i), 4, 0, "IriJob = true\nIriResource = \"pool\""))
	}
	for range 5 {
		p.Tick(ctx)
	}
	if got := served(m, "jobs_finished_total", "outcome", "completed"); got != 1205 {
		t.Errorf("completed = %v, want 1205 (follower at mark %d)", got, p.follow.mark)
	}
}

// TestFollowerOneSecondPages: more records in one second than a page
// holds are read, and the follower goes past them; a read cut short at
// the page limit goes on at the next poll.
func TestFollowerOneSecondPages(t *testing.T) {
	ctx := context.Background()
	c := &clock{t: time.Unix(1700000000, 0)}
	h := &fakeHistory{}
	m := newAt(c)
	p := m.NewPersister(PersistOptions{DB: store.NewMemory(), Instance: "a", History: h, Logger: quiet})
	_ = p.Load(ctx)
	p.Tick(ctx)
	for i := range 2500 {
		h.add(historyAd(fmt.Sprintf("s%d", i), 1700000010, 4, 0, "IriJob = true\nIriResource = \"pool\""))
	}
	// More pages than one poll reads, all inside one overlap: a poll that
	// started over from the overlap would never reach the last.
	for i := range followPage * (followPages + 5) {
		h.add(historyAd(fmt.Sprintf("p%d", i), 1700000020+int64(i/50), 4, 0, "IriJob = true\nIriResource = \"pool\""))
	}
	want := float64(2500 + followPage*(followPages+5))
	polls := 0
	for ; polls < 5 && served(m, "jobs_finished_total", "outcome", "completed") < want; polls++ {
		p.Tick(ctx)
	}
	if got := served(m, "jobs_finished_total", "outcome", "completed"); got != want || polls < 2 {
		t.Errorf("completed = %v after %d polls, want %v over at least 2", got, polls, want)
	}
}

// TestUserChosenLabels: the values users can put in their jobs' attributes
// never become labels, and do not use up the operations' cap; only jobs
// with every attribute the server sets are counted.
func TestUserChosenLabels(t *testing.T) {
	ctx := context.Background()
	c := &clock{t: time.Unix(1700000000, 0)}
	h := &fakeHistory{}
	m := newAt(c)
	p := m.NewPersister(PersistOptions{DB: store.NewMemory(), Instance: "a", History: h, Logger: quiet})
	_ = p.Load(ctx)
	p.Tick(ctx)
	h.add(historyAd("x1", 1700000010, 4, 0, "IriJob = true\nIriResource = \"alice-secret-project\""))
	for i := range 250 {
		h.add(historyAd(fmt.Sprintf("t%d", i), 1700000020, 4, 0, fmt.Sprintf("IriTask = true\nIriTaskOp = \"bogus%d\"", i)))
	}
	// IriJob alone, without what the server sets beside it.
	h.add(rawHistoryAd("bare", 1700000030, 4, 0, "IriJob = true\nIriResource = \"pool\""))
	p.Tick(ctx)
	m.Request("launchJob", 200, time.Millisecond, false)
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	body := rec.Body.String()
	if strings.Contains(body, `resource="alice-secret-project"`) || strings.Contains(body, "bogus") {
		t.Error("a user-chosen value is a label")
	}
	if !strings.Contains(body, `operation="launchJob"`) {
		t.Error("launchJob counted as other: task operations used up the operations' cap")
	}
	if got := served(m, "jobs_finished_total", "resource", Other); got != 1 {
		t.Errorf("jobs of unknown resources: %v, want 1", got)
	}
	if got := served(m, "tasks_finished_total", "operation", Other); got != 250 {
		t.Errorf("tasks of unknown operations: %v, want 250", got)
	}
	if got := served(m, "jobs_finished_total", "resource", "pool"); got != 0 {
		t.Errorf("a job with IriJob alone was counted: %v", got)
	}
}

// TestCrashThenClean: a crash, then a clean stop: the next start goes on
// from what was last served, without a jump.
func TestCrashThenClean(t *testing.T) {
	ctx := context.Background()
	db := store.NewMemory()
	c := &clock{t: time.Unix(1700000000, 0)}
	run := func(n int, clean bool) (first, last float64) {
		m := newAt(c)
		p := m.NewPersister(PersistOptions{DB: db, Instance: "a", Logger: quiet})
		_ = p.Load(ctx)
		first = served(m, "http_requests_total")
		for range n {
			m.Request("getJobs", 200, time.Millisecond, false)
		}
		_ = p.Save(ctx, false)
		last = served(m, "http_requests_total")
		if clean {
			_ = p.Save(ctx, true)
		}
		return first, last
	}
	run(1000, true)
	run(10, false) // crash
	_, cLast := run(5, true)
	dFirst, _ := run(1, true)
	if dFirst != cLast {
		t.Errorf("after a clean stop the series jumps from %v to %v", cLast, dFirst)
	}
	if got := storedTotal(t, db, "a", "Counters", "iri_http_requests_total"); got != 1016 {
		t.Errorf("lifetime total %v, want 1016", got)
	}
}

// TestLoadSanitizes: stored series are labelled as the live counters
// label them; those with other label names, or of unknown families, are
// dropped.
func TestLoadSanitizes(t *testing.T) {
	ctx := context.Background()
	db := store.NewMemory()
	js := `[{"n":"iri_jobs_total","l":{"resource":"alice-secret","action":"submit","outcome":"ok"},"v":3},` +
		`{"n":"iri_jobs_total","l":{"resource":"pool","action":"submit","outcome":"ok"},"v":2},` +
		`{"n":"iri_jobs_total","l":{"resource":"pool","action":"submit","outcome":"ok","__name__":"x"},"v":50},` +
		`{"n":"iri_jobs_total","l":{"resource":"pool","action":"submit"},"v":60},` +
		`{"n":"iri_tasks_total","l":{"operation":"bogus","outcome":"weird"},"v":4},` +
		`{"n":"iri_not_ours_total","v":70}]`
	row := fmt.Sprintf("MyType = \"IriMetricsTotals\"\nKind = \"totals\"\nInstance = \"a\"\nClean = true\nUpdated = 1\nCounters = %q\nServed = %q", js, js)
	if err := db.Put(ctx, Table, map[string]string{totalsKey("a"): row}); err != nil {
		t.Fatal(err)
	}
	m := newAt(&clock{t: time.Unix(1700000000, 0)})
	p := m.NewPersister(PersistOptions{DB: db, Instance: "a", Logger: quiet})
	if err := p.Load(ctx); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	body := rec.Body.String()
	for _, want := range []string{
		`iri_jobs_total{action="submit",outcome="ok",resource="other"} 3`,
		`iri_jobs_total{action="submit",outcome="ok",resource="pool"} 2`,
		`iri_tasks_total{operation="other",outcome="other"} 4`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %s", want)
		}
	}
	for _, bad := range []string{"alice-secret", "__name__", "bogus", "iri_not_ours"} {
		if strings.Contains(body, bad) {
			t.Errorf("served %q", bad)
		}
	}
	// The dropped series' values, looked for only on this server's own
	// series: the Go and process collectors' values vary from run to run.
	for _, line := range strings.Split(body, "\n") {
		if !strings.HasPrefix(line, "iri_") {
			continue
		}
		for _, bad := range []string{" 50", " 60", " 70"} {
			if strings.HasSuffix(line, bad) {
				t.Errorf("served %q", line)
			}
		}
	}
}

// TestPruneByKey: retention removes rows by their keys, whatever their
// attributes say, and the totals rows of instances that stopped writing.
func TestPruneByKey(t *testing.T) {
	ctx := context.Background()
	db := store.NewMemory()
	c := &clock{t: time.Unix(1700000000, 0)}
	old := c.now().Add(-30 * 24 * time.Hour).Unix()
	rows := map[string]string{
		"hour/b/1":           fmt.Sprintf("Kind = \"hour\"\nInstance = \"b\"\nHour = %d\nKey = \"totals/a\"\nRequests = 1", old/3600*3600),
		"userhour/b/1/alice": fmt.Sprintf("Kind = \"userhour\"\nInstance = \"b\"\nUser = \"alice\"\nHour = %d", old/3600*3600),
		"totals/gone":        fmt.Sprintf("Kind = \"totals\"\nInstance = \"gone\"\nUpdated = %d", old),
		"totals/recent":      fmt.Sprintf("Kind = \"totals\"\nInstance = \"recent\"\nUpdated = %d", c.now().Unix()-3600),
	}
	if err := db.Put(ctx, Table, rows); err != nil {
		t.Fatal(err)
	}
	m := newAt(c)
	p := m.NewPersister(PersistOptions{DB: db, Instance: "a", Logger: quiet})
	_ = p.Load(ctx)
	if err := p.Save(ctx, false); err != nil {
		t.Fatal(err)
	}
	keys := strings.Join(db.Keys(Table), " ")
	want := fmt.Sprintf("hour/a/%d totals/a totals/recent", hourOf(c.now()))
	if keys != want {
		t.Errorf("rows %q, want %q", keys, want)
	}
}

// TestNoDBStillFollows: with nothing to keep the counters in, the
// history is read and old hours leave memory.
func TestNoDBStillFollows(t *testing.T) {
	ctx := context.Background()
	c := &clock{t: time.Unix(1700000000, 0)}
	h := &fakeHistory{}
	m := newAt(c)
	p := m.NewPersister(PersistOptions{Instance: "a", History: h, Retention: 24 * time.Hour, Logger: quiet})
	_ = p.Load(ctx)
	p.Tick(ctx)
	m.Request("x", 200, 0, false)
	h.add(historyAd("j", 1700000010, 4, 0, "IriJob = true\nIriResource = \"pool\""))
	c.add(time.Minute)
	p.Tick(ctx)
	if got := served(m, "jobs_finished_total", "resource", "pool"); got != 1 {
		t.Errorf("finished without a DB: %v, want 1", got)
	}
	c.add(48 * time.Hour)
	p.Tick(ctx)
	p.mu.Lock()
	n := len(p.hours)
	p.mu.Unlock()
	if n != 1 {
		t.Errorf("%d hours in memory, want only the current one", n)
	}
}

// TestTestKeyNeverReads: a token signed by a temporary test key does not
// read /metrics, whatever account it maps to.
func TestTestKeyNeverReads(t *testing.T) {
	m := New(BuildInfo{})
	auth := authFunc(func(context.Context, string) (principal.Principal, error) {
		return principal.Principal{LocalUser: "ops", TestKey: "iri-test-1"}, nil
	})
	h := m.Protected(Access{Authenticators: []principal.Authenticator{auth}, IsAdmin: func(principal.Principal) bool { return true }})
	if code, _ := scrape(t, h, "Authorization", "Bearer x"); code != 403 {
		t.Errorf("test-key token: %d, want 403", code)
	}
}

type transferTasks struct {
	iri.Tasks
	read   int64
	output string
}

func (f *transferTasks) Submit(_ context.Context, _ principal.Principal, _ string, _ iri.FilesystemOp, request any) (string, error) {
	if up, ok := request.(iri.UploadRequest); ok {
		n, _ := io.Copy(io.Discard, up.Content)
		f.read = n
	}
	return "1.0-x", nil
}

func (f *transferTasks) Get(context.Context, principal.Principal, string) (api.Task, error) {
	st := api.TaskStatusCompleted
	res := map[string]any{"output": f.output}
	return api.Task{Id: "2.0-y", Status: &st, Result: &res, Command: &api.TaskCommand{Command: "download"}}, nil
}

// TestTransfers: each user's uploads and downloads through the API are
// counted, kept in the table and summed across instances; a download is
// counted once however often its result is read.
func TestTransfers(t *testing.T) {
	ctx := context.Background()
	db := store.NewMemory()
	c := &clock{t: time.Unix(1700000000, 0)}
	alice := principal.Principal{LocalUser: "alice"}
	run := func(inst string) (*Metrics, *Persister) {
		m := newAt(c)
		p := m.NewPersister(PersistOptions{DB: db, Instance: inst, Logger: quiet})
		_ = p.Load(ctx)
		return m, p
	}
	ma, pa := run("a")
	ft := &transferTasks{output: base64.StdEncoding.EncodeToString(make([]byte, 1001))}
	tk := ma.Tasks(ft)
	if _, err := tk.Submit(ctx, alice, "home", iri.OpUpload, iri.UploadRequest{Path: "/x", Content: bytes.NewReader(make([]byte, 5000))}); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		_, _ = tk.Get(ctx, alice, "2.0-y")
	}
	_, _ = tk.Get(ctx, principal.Principal{LocalUser: "bob"}, "3.0-z")
	_ = pa.Save(ctx, false)
	mb, pb := run("b")
	mb.Transfer("alice", true, 7)
	_ = pb.Save(ctx, false)
	got, err := pa.UserHours(ctx, "alice", c.now().Add(-time.Hour))
	if err != nil || len(got) != 1 {
		t.Fatalf("alice's hours %+v %v", got, err)
	}
	if b := got[0]; ft.read != 5000 || b.Uploads != 2 || b.BytesUploaded != 5007 || b.Downloads != 1 || b.BytesDownloaded != 1001 {
		t.Errorf("alice's transfers %+v (upload read %d)", b, ft.read)
	}
	if bob, _ := pa.UserHours(ctx, "bob", c.now().Add(-time.Hour)); len(bob) != 1 || bob[0].BytesDownloaded != 1001 {
		t.Errorf("bob's transfers %+v", bob)
	}
	if alice2, _ := pa.UserHours(ctx, "Alice", c.now().Add(-time.Hour)); len(alice2) != 0 {
		t.Errorf("Alice is not alice: %+v", alice2)
	}
}
