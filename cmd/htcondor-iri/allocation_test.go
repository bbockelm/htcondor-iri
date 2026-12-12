package main

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"

	"github.com/bbockelm/htcondor-iri/account/allocation"
	"github.com/bbockelm/htcondor-iri/account/allocation/allocationtest"
	"github.com/bbockelm/htcondor-iri/internal/config"
	"github.com/bbockelm/htcondor-iri/store"
)

// histMirror is an allocation.Mirror over fixed history and queue ads.
type histMirror struct{ history, queue []*classad.ClassAd }

func (m histMirror) Query(_ context.Context, table, constraint string, _ []string, _ int) ([]*classad.ClassAd, error) {
	rows := m.history
	if table == allocation.TableJobs {
		rows = m.queue
	}
	expr, err := classad.ParseExpr(constraint)
	if err != nil {
		return nil, err
	}
	var out []*classad.ClassAd
	for _, a := range rows {
		if b, err := expr.Eval(a).BoolValue(); err == nil && b {
			out = append(out, a)
		}
	}
	return out, nil
}

func (m histMirror) Ascending(ctx context.Context, table, constraint string, attrs []string, orderAttr string, limit int) ([]*classad.ClassAd, error) {
	out, err := m.Query(ctx, table, constraint, attrs, 0)
	slices.SortFunc(out, func(a, b *classad.ClassAd) int {
		x, _ := a.EvaluateAttrInt(orderAttr)
		y, _ := b.EvaluateAttrInt(orderAttr)
		return int(x - y)
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, err
}

func memoryAllocations(t *testing.T, history ...string) *allocation.Store {
	t.Helper()
	t.Setenv("CONDOR_CONFIG", "ONLY_ENV")
	st := allocation.NewStore(store.NewMemory(), "fac")
	var m histMirror
	// bob's idle job: 2 h on one node reserved.
	q, err := classad.Parse(`[GlobalJobId = "ap#3.0#1"; ClusterId = 3; ProcId = 0; Owner = "bob"; ProjectName = "Physics"; JobStatus = 1; AllowedExecuteDuration = 7200; RequestCpus = 1; RemoteWallClockTime = 0; IriJob = true]`)
	if err != nil {
		t.Fatal(err)
	}
	m.queue = append(m.queue, q)
	for _, h := range history {
		ad, err := classad.Parse(h)
		if err != nil {
			t.Fatal(err)
		}
		m.history = append(m.history, ad)
	}
	old := openAllocations
	log := allocationtest.SliceLog{Ads: func() []*classad.ClassAd { return m.history }}
	openAllocations = func(*config.Config) (*allocation.Store, allocation.Mirror, allocation.HistoryLog, allocation.Holder, error) {
		return st, m, log, nil, nil
	}
	t.Cleanup(func() { openAllocations = old })
	return st
}

func TestAllocationCLI(t *testing.T) {
	now := time.Now().Unix()
	st := memoryAllocations(t,
		`[GlobalJobId = "ap#1.0#1"; ClusterId = 1; ProcId = 0; Owner = "alice"; ProjectName = "Physics"; RemoteWallClockTime = 7200; RequestCpus = 1; EnteredHistoryTime = `+itoa(now-60)+`]`,
		`[GlobalJobId = "ap#2.0#1"; ClusterId = 2; ProcId = 0; Owner = "bob"; ProjectName = "Physics"; RemoteWallClockTime = 3600; RequestCpus = 1; EnteredHistoryTime = `+itoa(now-30)+`]`,
	)
	conf := exampleConfig(t)
	ctx := context.Background()
	ok := func(args ...string) string {
		t.Helper()
		code, out, errs := runCmd(append([]string{"allocation"}, args...)...)
		if code != 0 {
			t.Fatalf("%v: %d %s", args, code, errs)
		}
		return out
	}
	steps := 0

	id := strings.TrimSpace(ok("create", "-config", conf, "-project", "Physics", "-amount", "100", "-from", "-1h", "-reason", "FY27 award"))
	steps++
	if code, _, errs := runCmd("allocation", "create", "-config", conf, "-project", "Physics", "-amount", "5", "-reason", "dup"); code != 1 || !strings.Contains(errs, "may not overlap") {
		t.Errorf("overlapping create: %d %s", code, errs)
	}
	steps++
	if code, _, _ := runCmd("allocation", "create", "-config", conf, "-project", "Physics", "-amount", "5"); code != 2 {
		t.Errorf("create without a reason: %d; want 2", code)
	}
	steps++

	out := ok("reconcile-now", "-config", conf, "-json")
	var res allocation.PassResult
	if err := json.Unmarshal([]byte(out), &res); err != nil || res.Charged != 2 {
		t.Errorf("reconcile-now: %s (%v); want 2 charged", out, err)
	}
	steps++
	if out := ok("reconcile-now", "-config", conf); !strings.Contains(out, "charged 0 jobs") {
		t.Errorf("second reconcile-now: %q", out)
	}
	steps++

	ok("adjust", "-config", conf, "-project", "Physics", "-credit", "1", "-reason", "node failure")
	steps++
	if code, _, _ := runCmd("allocation", "adjust", "-config", conf, "-project", "Physics", "-credit", "1", "-debit", "2", "-reason", "x"); code != 2 {
		t.Errorf("adjust with both credit and debit: %d", code)
	}
	steps++
	ok("set", "Physics", "-config", conf, "-amount", "150", "-reason", "supplement")
	steps++

	out = ok("list", "-config", conf, "-json")
	var rows []struct {
		ID        string  `json:"id"`
		Amount    float64 `json:"amount"`
		Remaining float64 `json:"remaining"`
		Usage     allocation.Usage
	}
	if err := json.Unmarshal([]byte(out), &rows); err != nil || len(rows) != 1 {
		t.Fatalf("list: %s %v", out, err)
	}
	// 2 + 1 node-hours, less a 1 node-hour credit; 2 reserved by bob's idle job.
	if r := rows[0]; r.ID != id || r.Amount != 150 || r.Usage.NodeHours != 2 || r.Usage.Jobs != 2 || r.Remaining != 146 {
		t.Errorf("list row %+v", r)
	}
	steps++

	out = ok("usage", "-config", conf, "-project", "Physics", "-user", "bob")
	if !strings.Contains(out, "1 node-hours (1 finished jobs") || !strings.Contains(out, "2 reserved by 1 queued jobs") ||
		!strings.Contains(out, "bob") || strings.Contains(out, "alice") {
		t.Errorf("bob's usage: %q", out)
	}
	steps++

	out = ok("show", id, "-config", conf)
	for _, want := range []string{"Amount      150 node-hours", "Remaining   146", "Reserved    2 node-hours by 1 queued jobs", "create", "set", "adjust", "FY27 award", "amount 100 -> 150"} {
		if !strings.Contains(out, want) {
			t.Errorf("show lacks %q:\n%s", want, out)
		}
	}
	steps++

	ok("expire", "Physics", "-config", conf, "-reason", "ended")
	if _, active, _ := st.Active(ctx, "Physics", time.Now().Add(time.Second)); active {
		t.Error("still active after expire")
	}
	steps++
	ok("delete", id, "-config", conf, "-reason", "cleanup")
	if a, _ := st.Get(ctx, id); !a.Deleted {
		t.Error("not deleted")
	}
	steps++
	changes, _ := st.Changes(ctx, "Physics", "")
	if len(changes) != 5 {
		t.Errorf("%d change records; want create, adjust, set, expire, delete", len(changes))
	}
	for _, c := range changes {
		if c.Actor == "" {
			t.Errorf("change without an actor: %+v", c)
		}
	}
	steps++
	if steps != 14 {
		t.Fatalf("%d steps ran", steps)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
