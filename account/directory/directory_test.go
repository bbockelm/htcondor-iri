package directory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	htcondor "github.com/htcondor/golang-htcondor"
)

var ctx = context.Background()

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

// records is a schedd's user records: name -> (enabled, reason); a name
// missing has no record. It answers QUERY_USERREC_ADS by evaluating the
// constraint against each record, as the schedd does.
type records struct {
	mu      sync.Mutex
	recs    map[string]*htcondor.UserRecord
	fail    error
	queries int
}

func newRecords() *records { return &records{recs: map[string]*htcondor.UserRecord{}} }

func (r *records) set(user string, enabled *bool, reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ad := classad.New()
	ad.InsertAttrString("User", user+"@example.org")
	if enabled != nil {
		ad.InsertAttrBool("Enabled", *enabled)
	}
	if reason != "" {
		ad.InsertAttrString("DisableReason", reason)
	}
	r.recs[user] = &htcondor.UserRecord{User: user + "@example.org", Enabled: enabled, DisableReason: reason, Ad: ad}
}

func (r *records) disable(user, reason string) { f := false; r.set(user, &f, reason) }
func (r *records) enable(user string)          { t := true; r.set(user, &t, "") }

func (r *records) QueryUserRecords(_ context.Context, o *htcondor.UserRecordQueryOptions) ([]htcondor.UserRecord, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.queries++
	if r.fail != nil {
		return nil, r.fail
	}
	expr, err := classad.ParseExpr(o.Constraint)
	if err != nil {
		return nil, err
	}
	var out []htcondor.UserRecord
	for _, rec := range r.recs {
		if b, err := expr.Eval(rec.Ad).BoolValue(); err == nil && b {
			out = append(out, *rec)
		}
	}
	return out, nil
}

func (r *records) schedd() *Schedd {
	return &Schedd{UIDDomain: "example.org", Records: func(c context.Context) (UserRecords, context.Context, error) { return r, c, nil }}
}

type changes struct {
	mu  sync.Mutex
	all []Change
}

func (c *changes) add(ch Change) { c.mu.Lock(); c.all = append(c.all, ch); c.mu.Unlock() }
func (c *changes) list() []Change {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Change(nil), c.all...)
}

func newChecker(t *testing.T, b Backend, clk *clock, required bool, ch *changes) *Checker {
	t.Helper()
	c, err := New(Options{Backend: b, TTL: 30 * time.Second, MaxStale: 120 * time.Second, Required: required, Now: clk.now, OnChange: ch.add})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func suspended(err error) bool {
	var se *SuspendedError
	return errors.As(err, &se) && errors.Is(err, ErrSuspended)
}

// TestScheddCheck: a disabled record is suspended, with its reason; an
// absent record, or one without Enabled, is active; answers are used for
// the TTL and refreshed after it; becoming suspended and active again
// reach OnChange.
func TestScheddCheck(t *testing.T) {
	clk := &clock{t: time.Unix(1800000000, 0)}
	recs := newRecords()
	recs.disable("bob", "Account review")
	recs.set("carol", nil, "")
	recs.enable("dave")
	var ch changes
	c := newChecker(t, recs.schedd(), clk, false, &ch)
	if err := c.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	checks := 0
	for user, want := range map[string]bool{"alice": false, "bob": true, "carol": false, "dave": false} {
		err := c.Check(ctx, user)
		if suspended(err) != want || (!want && err != nil) {
			t.Errorf("%s: %v", user, err)
		}
		checks++
	}
	var se *SuspendedError
	if err := c.Check(ctx, "bob"); !errors.As(err, &se) || se.Reason != "Account review" {
		t.Errorf("bob's reason: %v", err)
	}
	if got := ch.list(); len(got) != 1 || got[0].User != "bob" || !got[0].Suspended || !got[0].Initial {
		t.Errorf("first changes %+v", got)
	}

	// Within the TTL nothing is read again.
	n := recs.queries
	recs.disable("alice", "")
	clk.add(10 * time.Second)
	if err := c.Check(ctx, "alice"); err != nil {
		t.Errorf("alice within the TTL: %v", err)
	}
	if recs.queries != n {
		t.Errorf("%d queries within the TTL", recs.queries-n)
	}
	// After it, alice is suspended, and that is a change.
	clk.add(25 * time.Second)
	if err := c.Check(ctx, "alice"); !suspended(err) {
		t.Errorf("alice after the TTL: %v", err)
	}
	recs.enable("bob")
	clk.add(31 * time.Second)
	if err := c.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.Check(ctx, "bob"); err != nil {
		t.Errorf("bob enabled again: %v", err)
	}
	got := ch.list()
	if len(got) != 3 || got[1] != (Change{User: "alice", Suspended: true}) || got[2] != (Change{User: "bob"}) {
		t.Errorf("changes %+v", got)
	}
	if checks != 4 {
		t.Fatalf("%d checks", checks)
	}
}

// TestFailClosed: with no answer yet every account is unavailable; an
// answer is used up to MaxStale while the directory cannot be read, and
// then every account is unavailable until it answers again.
func TestFailClosed(t *testing.T) {
	clk := &clock{t: time.Unix(1800000000, 0)}
	recs := newRecords()
	recs.fail = errors.New("schedd down")
	c := newChecker(t, recs.schedd(), clk, false, &changes{})
	if err := c.Check(ctx, "alice"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("before the first answer: %v", err)
	}
	recs.fail = nil
	if err := c.Check(ctx, "alice"); err != nil {
		t.Fatalf("first answer: %v", err)
	}
	recs.fail = errors.New("schedd down")
	for _, d := range []time.Duration{31 * time.Second, 60 * time.Second, 29 * time.Second} {
		clk.add(d) // 31, 91, 120 s old
		if err := c.Check(ctx, "alice"); err != nil {
			t.Errorf("an answer %v old: %v", d, err)
		}
	}
	clk.add(time.Second)
	if err := c.Check(ctx, "alice"); !errors.Is(err, ErrUnavailable) {
		t.Errorf("past MaxStale: %v", err)
	}
	recs.fail = nil
	if err := c.Check(ctx, "alice"); err != nil {
		t.Errorf("answering again: %v", err)
	}
}

// TestRequired: with Required an account with no record is refused, and
// one with a record accepted.
func TestRequired(t *testing.T) {
	clk := &clock{t: time.Unix(1800000000, 0)}
	recs := newRecords()
	recs.enable("alice")
	c := newChecker(t, recs.schedd(), clk, true, &changes{})
	if err := c.Check(ctx, "alice"); err != nil {
		t.Errorf("alice: %v", err)
	}
	var se *SuspendedError
	if err := c.Check(ctx, "nobody"); !errors.As(err, &se) || !se.Absent {
		t.Errorf("nobody: %v", err)
	}
}

func TestRefusalRate(t *testing.T) {
	clk := &clock{t: time.Unix(1800000000, 0)}
	c := newChecker(t, newRecords().schedd(), clk, false, &changes{})
	got := []bool{c.Refusal("bob"), c.Refusal("bob"), c.Refusal("alice")}
	clk.add(61 * time.Second)
	got = append(got, c.Refusal("bob"))
	if fmt.Sprint(got) != "[true false true true]" {
		t.Errorf("refusals recorded %v", got)
	}
}

// fakeSCIM serves /Users?filter= over the same records, as the AP's SCIM
// directory does: userName eq "x" and active eq false.
func fakeSCIM(t *testing.T, recs *records, multiAP map[string]map[string]bool) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer scim-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		recs.mu.Lock()
		fail := recs.fail
		var users []map[string]any
		filter := r.URL.Query().Get("filter")
		for name, rec := range recs.recs {
			// active: enabled on this AP, or with per-AP entries, on any.
			active := !rec.IsDisabled()
			ext := map[string]any{}
			if rec.DisableReason != "" {
				ext["disableReason"] = rec.DisableReason
			}
			if aps, ok := multiAP[name]; ok {
				var list []map[string]any
				active = false
				for ap, en := range aps {
					e := map[string]any{"name": ap, "active": en}
					if !en {
						e["disableReason"] = rec.DisableReason
					}
					list = append(list, e)
					active = active || en
				}
				ext["aps"] = list
			}
			match := false
			switch {
			case filter == "active pr":
				match = true
			case filter == "active eq false":
				match = !active
			case strings.HasPrefix(filter, "userName eq "):
				match = filter == fmt.Sprintf("userName eq %q", name)
			}
			if !match {
				continue
			}
			users = append(users, map[string]any{"id": name, "userName": name, "active": active, APExtension: ext})
		}
		recs.mu.Unlock()
		if fail != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/scim+json")
		_ = json.NewEncoder(w).Encode(map[string]any{"totalResults": len(users), "Resources": users})
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestDifferential: one set of records read through the schedd directory
// and through the SCIM directory gives the same answers: active,
// disabled with its reason, absent, and enabled again.
func TestDifferential(t *testing.T) {
	recs := newRecords()
	srv := fakeSCIM(t, recs, nil)
	scim := &SCIM{Client: &HTTPClient{BaseURL: srv.URL, HTTP: srv.Client(), Token: nil}, ScheddName: "ap.example.org"}
	scim.Client.(*HTTPClient).HTTP.Transport = bearer{srv.Client().Transport}
	backends := []Backend{recs.schedd(), scim}
	answers := func() string {
		var out []string
		for _, b := range backends {
			dis, err := b.Disabled(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var row []string
			for _, u := range []string{"alice", "bob", "carol", "nobody"} {
				rec, err := b.Lookup(ctx, u)
				if err != nil {
					t.Fatal(err)
				}
				row = append(row, fmt.Sprintf("%s:%v/%v/%q/%q", u, rec.Present, rec.Disabled, rec.Reason, dis[u]))
			}
			out = append(out, strings.Join(row, " "))
		}
		if out[0] != out[1] {
			t.Errorf("schedd: %s\nscim:   %s", out[0], out[1])
		}
		return out[0]
	}
	recs.enable("alice")
	recs.disable("bob", "Account review")
	recs.set("carol", nil, "")
	first := answers()
	if !strings.Contains(first, `bob:true/true/"Account review"/"Account review"`) || !strings.Contains(first, `nobody:false/false`) {
		t.Errorf("answers %s", first)
	}
	recs.enable("bob")
	if second := answers(); !strings.Contains(second, `bob:true/false/""/""`) {
		t.Errorf("after enabling bob: %s", second)
	}
}

// bearer adds the SCIM API key.
type bearer struct{ rt http.RoundTripper }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer scim-key")
	return b.rt.RoundTrip(r)
}

// TestSCIMMultiAP: in multi-AP mode active means enabled on any AP. An
// account disabled on this AP and enabled on another is active in the
// directory and absent from active eq false, yet suspended here: the
// checker reads this AP's entry, one account at a time. An account with
// no entry for this AP has no record here.
func TestSCIMMultiAP(t *testing.T) {
	recs := newRecords()
	recs.disable("alice", "AP review")
	recs.enable("bob")
	srv := fakeSCIM(t, recs, map[string]map[string]bool{
		"alice": {"ap.example.org": false, "ap2.example.org": true},
		"bob":   {"ap.example.org": true},
	})
	client := &HTTPClient{BaseURL: srv.URL, HTTP: &http.Client{Transport: bearer{http.DefaultTransport}}}
	inactive, err := client.InactiveUsers(ctx)
	if err != nil || len(inactive) != 0 {
		t.Fatalf("active eq false lists %+v %v: alice is active on ap2", inactive, err)
	}
	scim := &SCIM{Client: client, ScheddName: "ap.example.org"}
	var ch changes
	clk := &clock{t: time.Unix(1800000000, 0)}
	c := newChecker(t, scim, clk, false, &ch)
	if err := c.Refresh(ctx); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if scim.Bulk() {
		t.Error("still bulk with per-AP entries")
	}
	var se *SuspendedError
	if err := c.Check(ctx, "alice"); !errors.As(err, &se) || se.Reason != "AP review" {
		t.Errorf("alice, disabled here and enabled on ap2: %v", err)
	}
	if err := c.Check(ctx, "bob"); err != nil {
		t.Errorf("bob: %v", err)
	}
	if got := ch.list(); len(got) != 1 || got[0].User != "alice" || !got[0].Suspended {
		t.Errorf("changes %+v", got)
	}
	other := &SCIM{Client: client, ScheddName: "ap2.example.org"}
	if rec, err := other.Lookup(ctx, "alice"); err != nil || rec.Disabled || !rec.Present {
		t.Errorf("alice on ap2: %+v %v", rec, err)
	}
	if rec, err := other.Lookup(ctx, "bob"); err != nil || rec.Present {
		t.Errorf("bob on ap2, where he has no entry: %+v %v", rec, err)
	}
	// Through the fallback, too.
	fb := newChecker(t, &Fallback{Primary: &SCIM{Client: client, ScheddName: "ap.example.org"}, Secondary: recs.schedd()}, clk, false, &changes{})
	if err := fb.Check(ctx, "alice"); !suspended(err) {
		t.Errorf("alice through the fallback: %v", err)
	}
}

// TestFallback: SCIM unreachable, the schedd answers; with both down the
// checker fails closed past MaxStale.
func TestFallback(t *testing.T) {
	recs := newRecords()
	recs.disable("bob", "r")
	down := newRecords()
	down.fail = errors.New("SCIM down")
	srv := fakeSCIM(t, down, nil)
	f := &Fallback{Primary: &SCIM{Client: &HTTPClient{BaseURL: srv.URL, HTTP: &http.Client{Transport: bearer{http.DefaultTransport}}}}, Secondary: recs.schedd()}
	clk := &clock{t: time.Unix(1800000000, 0)}
	c := newChecker(t, f, clk, false, &changes{})
	if err := c.Check(ctx, "bob"); !suspended(err) {
		t.Errorf("bob through the fallback: %v", err)
	}
	if err := c.Check(ctx, "alice"); err != nil {
		t.Errorf("alice through the fallback: %v", err)
	}
	recs.fail = errors.New("schedd down")
	clk.add(121 * time.Second)
	if err := c.Check(ctx, "alice"); !errors.Is(err, ErrUnavailable) {
		t.Errorf("both down: %v", err)
	}
	none := newChecker(t, f.Primary, &clock{t: time.Unix(1800000000, 0)}, false, &changes{})
	if err := none.Check(ctx, "alice"); !errors.Is(err, ErrUnavailable) {
		t.Errorf("SCIM down without a fallback: %v", err)
	}
}

// perAccount is a backend that looks accounts up one at a time.
type perAccount struct {
	*Schedd
}

func (perAccount) Bulk() bool { return false }

// TestPerAccount: a backend without a bulk list caches each account for
// the TTL and sees it become suspended at a refresh.
func TestPerAccount(t *testing.T) {
	clk := &clock{t: time.Unix(1800000000, 0)}
	recs := newRecords()
	var ch changes
	c := newChecker(t, perAccount{recs.schedd()}, clk, false, &ch)
	if err := c.Check(ctx, "alice"); err != nil {
		t.Fatal(err)
	}
	recs.disable("alice", "x")
	clk.add(31 * time.Second)
	if err := c.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.Check(ctx, "alice"); !suspended(err) {
		t.Errorf("alice: %v", err)
	}
	if got := ch.list(); len(got) != 1 || !got[0].Suspended || got[0].Initial {
		t.Errorf("changes %+v", got)
	}
	if d := c.Disabled(); d["alice"] != "x" {
		t.Errorf("Disabled() %v", d)
	}
}

// TestPerAccountFailClosed: an account looked up one at a time keeps its
// answer while the directory cannot be read, up to MaxStale; past it the
// check answers ErrUnavailable, for an active and a suspended account.
func TestPerAccountFailClosed(t *testing.T) {
	clk := &clock{t: time.Unix(1800000000, 0)}
	recs := newRecords()
	recs.disable("bob", "r")
	c := newChecker(t, perAccount{recs.schedd()}, clk, false, &changes{})
	if err := c.Check(ctx, "alice"); err != nil {
		t.Fatal(err)
	}
	if err := c.Check(ctx, "bob"); !suspended(err) {
		t.Fatalf("bob: %v", err)
	}
	recs.mu.Lock()
	recs.fail = errors.New("schedd down")
	recs.mu.Unlock()
	clk.add(120 * time.Second)
	if err := c.Check(ctx, "alice"); err != nil {
		t.Errorf("alice at MaxStale: %v", err)
	}
	if err := c.Check(ctx, "bob"); !suspended(err) {
		t.Errorf("bob at MaxStale: %v", err)
	}
	clk.add(time.Second)
	for _, u := range []string{"alice", "bob", "carol"} {
		if err := c.Check(ctx, u); !errors.Is(err, ErrUnavailable) {
			t.Errorf("%s past MaxStale: %v", u, err)
		}
	}
}

// TestSCIMNotAList: a 200 answer that is not a SCIM list (a proxy's login
// page) is an error, not an empty directory.
func TestSCIMNotAList(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<html><body>Sign in</body></html>"))
	}))
	t.Cleanup(srv.Close)
	sc := &SCIM{Client: &HTTPClient{BaseURL: srv.URL, HTTP: srv.Client()}}
	if d, err := sc.Disabled(ctx); err == nil {
		t.Errorf("Disabled answered %v", d)
	}
	if r, err := sc.Lookup(ctx, "alice"); err == nil {
		t.Errorf("Lookup answered %+v", r)
	}
	c := newChecker(t, sc, &clock{t: time.Unix(1800000000, 0)}, false, &changes{})
	if err := c.Check(ctx, "alice"); !errors.Is(err, ErrUnavailable) {
		t.Errorf("check: %v", err)
	}
}
