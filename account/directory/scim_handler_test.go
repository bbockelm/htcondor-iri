package directory

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/webapi/scim"
)

// scimRecords is records as golang-htcondor's SCIM directory reads a
// schedd: owner records answer the query, there are no project records,
// and writes are refused.
type scimRecords struct{ *records }

func (scimRecords) QueryProjectRecords(context.Context, *htcondor.UserRecordQueryOptions) ([]htcondor.UserRecord, error) {
	return nil, nil
}

var errReadOnly = errors.New("read-only records")

func (scimRecords) CreateUserRecord(context.Context, string, bool, htcondor.UserRecordAttrs) (*htcondor.UserRecordActionResult, error) {
	return nil, errReadOnly
}

func (scimRecords) CreateProjectRecord(context.Context, string, bool, htcondor.UserRecordAttrs) (*htcondor.UserRecordActionResult, error) {
	return nil, errReadOnly
}

func (scimRecords) UpdateUserRecord(context.Context, htcondor.UserRecordKind, string, *bool, htcondor.UserRecordAttrs) (*htcondor.UserRecordActionResult, error) {
	return nil, errReadOnly
}

func (scimRecords) DisableUserRecord(context.Context, htcondor.UserRecordKind, string, string) (*htcondor.UserRecordActionResult, error) {
	return nil, errReadOnly
}

// keyAuthorizer accepts the bearer scim-key with scim:read.
type keyAuthorizer struct{}

func (keyAuthorizer) Authorize(r *http.Request) (*scim.Caller, *scim.Error) {
	if r.Header.Get("Authorization") != "Bearer scim-key" {
		return nil, &scim.Error{Status: http.StatusUnauthorized, Detail: "no credential"}
	}
	return &scim.Caller{Holder: "iri", Credential: "apikey:test", Read: true}, nil
}

// realSCIM serves golang-htcondor's SCIM handler over dir at /scim/v2 and
// returns a client of it.
func realSCIM(t *testing.T, dir scim.Directory) *HTTPClient {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle("/scim/v2/", scim.NewHandler(scim.Config{Directory: dir, Authorizer: keyAuthorizer{}, BasePath: "/scim/v2"}))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &HTTPClient{BaseURL: srv.URL + "/scim/v2", HTTP: &http.Client{Transport: bearer{http.DefaultTransport}}}
}

// TestSCIMHandlerDifferential: the same records read through the schedd
// directory and through golang-htcondor's SCIM handler give the same
// answers (active, disabled with its reason, no Enabled, absent, enabled
// again), and more inactive Users than one page are all listed.
func TestSCIMHandlerDifferential(t *testing.T) {
	recs := newRecords()
	client := realSCIM(t, scim.NewAPDirectory(scim.APDirectoryConfig{Records: scimRecords{recs}, Domain: "example.org"}))
	sc := &SCIM{Client: client, ScheddName: "ap.example.org"}
	backends := []Backend{recs.schedd(), sc}
	users := []string{"alice", "bob", "carol", "nobody"}
	answers := func() string {
		t.Helper()
		var out []string
		for _, b := range backends {
			dis, err := b.Disabled(ctx)
			if err != nil {
				t.Fatalf("%s: %v", b.Name(), err)
			}
			var row []string
			for _, u := range users {
				rec, err := b.Lookup(ctx, u)
				if err != nil {
					t.Fatalf("%s %s: %v", b.Name(), u, err)
				}
				row = append(row, fmt.Sprintf("%s:%v/%v/%q/%q", u, rec.Present, rec.Disabled, rec.Reason, dis[u]))
			}
			out = append(out, fmt.Sprintf("%d %s", len(dis), strings.Join(row, " ")))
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
	if !strings.HasPrefix(first, "1 ") || !strings.Contains(first, `bob:true/true/"Account review"/"Account review"`) ||
		!strings.Contains(first, `carol:true/false/""/""`) || !strings.Contains(first, `nobody:false/false`) {
		t.Errorf("answers %s", first)
	}
	recs.enable("bob")
	if second := answers(); !strings.HasPrefix(second, "0 ") || !strings.Contains(second, `bob:true/false/""/""`) {
		t.Errorf("after enabling bob: %s", second)
	}
	// More inactive Users than the handler's largest page.
	for i := range scim.DefaultMaxResults + 50 {
		recs.disable(fmt.Sprintf("u%03d", i), "bulk")
	}
	if third := answers(); !strings.HasPrefix(third, fmt.Sprint(scim.DefaultMaxResults+50, " ")) {
		t.Errorf("after disabling %d: %s", scim.DefaultMaxResults+50, third[:min(len(third), 80)])
	}
	if !sc.Bulk() {
		t.Error("a single-AP directory is read one account at a time")
	}
}

// TestSCIMHandlerMultiAP: golang-htcondor's multi-AP directory over two
// schedds. alice, disabled here and enabled on ap2, is active in the
// directory and suspended here; bob, with no record here, is absent here
// and active on ap2.
func TestSCIMHandlerMultiAP(t *testing.T) {
	here, there := newRecords(), newRecords()
	here.disable("alice", "AP review")
	there.enable("alice")
	there.enable("bob")
	dir := scim.NewMultiAPDirectory(scim.MultiAPConfig{Domain: "example.org", Members: func() []scim.Member {
		return []scim.Member{{Name: "ap.example.org", Records: scimRecords{here}}, {Name: "ap2.example.org", Records: scimRecords{there}}}
	}})
	client := realSCIM(t, dir)
	if inactive, err := client.InactiveUsers(ctx); err != nil || len(inactive) != 0 {
		t.Fatalf("active eq false lists %+v %v: alice is active on ap2", inactive, err)
	}
	sc := &SCIM{Client: client, ScheddName: "ap.example.org"}
	clk := &clock{t: time.Unix(1800000000, 0)}
	var ch changes
	c := newChecker(t, sc, clk, false, &ch)
	if err := c.Refresh(ctx); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if sc.Bulk() {
		t.Error("still bulk with per-AP entries")
	}
	var se *SuspendedError
	if err := c.Check(ctx, "alice"); !errors.As(err, &se) || se.Reason != "AP review" {
		t.Errorf("alice, disabled here and enabled on ap2: %v", err)
	}
	if rec, err := sc.Lookup(ctx, "bob"); err != nil || rec.Present {
		t.Errorf("bob, with no record here: %+v %v", rec, err)
	}
	other := &SCIM{Client: client, ScheddName: "ap2.example.org"}
	for _, u := range []string{"alice", "bob"} {
		if rec, err := other.Lookup(ctx, u); err != nil || !rec.Present || rec.Disabled {
			t.Errorf("%s on ap2: %+v %v", u, rec, err)
		}
	}
	if got := ch.list(); len(got) != 1 || got[0].User != "alice" || !got[0].Suspended {
		t.Errorf("changes %+v", got)
	}
}

// TestSCIMHandlerDown: a schedd the SCIM directory cannot read is an
// error, not an empty answer: the checker fails closed past MaxStale, or
// the fallback reads the schedd directly.
func TestSCIMHandlerDown(t *testing.T) {
	recs := newRecords()
	recs.disable("bob", "r")
	client := realSCIM(t, scim.NewAPDirectory(scim.APDirectoryConfig{Records: scimRecords{recs}, Domain: "example.org"}))
	sc := &SCIM{Client: client}
	clk := &clock{t: time.Unix(1800000000, 0)}
	c := newChecker(t, sc, clk, false, &changes{})
	if err := c.Check(ctx, "bob"); !suspended(err) {
		t.Fatalf("bob: %v", err)
	}
	recs.mu.Lock()
	recs.fail = errors.New("schedd down")
	recs.mu.Unlock()
	if _, err := sc.Disabled(ctx); err == nil {
		t.Fatal("a SCIM directory that cannot read its schedd answered")
	}
	if _, err := sc.Lookup(ctx, "alice"); err == nil {
		t.Fatal("a SCIM lookup that cannot read its schedd answered")
	}
	clk.add(60 * time.Second)
	if err := c.Check(ctx, "bob"); !suspended(err) {
		t.Errorf("bob within MaxStale: %v", err)
	}
	clk.add(61 * time.Second)
	if err := c.Check(ctx, "alice"); !errors.Is(err, ErrUnavailable) {
		t.Errorf("alice past MaxStale: %v", err)
	}
	direct := newRecords()
	direct.disable("bob", "r")
	fb := newChecker(t, &Fallback{Primary: sc, Secondary: direct.schedd()}, clk, false, &changes{})
	if err := fb.Check(ctx, "bob"); !suspended(err) {
		t.Errorf("bob through the fallback: %v", err)
	}
	if err := fb.Check(ctx, "alice"); err != nil {
		t.Errorf("alice through the fallback: %v", err)
	}
	// One account at a time, as in multi-AP mode and with Required.
	f := &Fallback{Primary: sc, Secondary: direct.schedd()}
	if rec, err := f.Lookup(ctx, "bob"); err != nil || !rec.Present || !rec.Disabled || rec.Reason != "r" {
		t.Errorf("bob looked up through the fallback: %+v %v", rec, err)
	}
	req := newChecker(t, f, clk, true, &changes{})
	var se *SuspendedError
	if err := req.Check(ctx, "nobody"); !errors.As(err, &se) || !se.Absent {
		t.Errorf("nobody, with no record, Required, through the fallback: %v", err)
	}
}
