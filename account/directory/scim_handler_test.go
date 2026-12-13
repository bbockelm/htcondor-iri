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
// an existing owner record can be updated (as a SCIM DELETE does), and
// other writes are refused.
type scimRecords struct{ *records }

func (r scimRecords) UpdateUserRecord(_ context.Context, kind htcondor.UserRecordKind, name string, enabled *bool, attrs htcondor.UserRecordAttrs) (*htcondor.UserRecordActionResult, error) {
	if kind != htcondor.UserRecordOwner {
		return nil, errReadOnly
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	user, _, _ := strings.Cut(name, "@")
	rec, ok := r.recs[user]
	if !ok || rec.User != name {
		return &htcondor.UserRecordActionResult{}, nil
	}
	ad := rec.Ad
	nr := htcondor.UserRecord{User: rec.User, Enabled: rec.Enabled, DisableReason: rec.DisableReason, Ad: ad}
	if enabled != nil {
		e := *enabled
		nr.Enabled = &e
		ad.InsertAttrBool("Enabled", e)
	}
	for k, v := range attrs {
		switch v := v.(type) {
		case nil:
			ad.Delete(k)
		case bool:
			ad.InsertAttrBool(k, v)
		case string:
			ad.InsertAttrString(k, v)
			if k == "DisableReason" {
				nr.DisableReason = v
			}
		default:
			return nil, fmt.Errorf("attribute %s: %T", k, v)
		}
	}
	r.recs[user] = &nr
	return &htcondor.UserRecordActionResult{NumAds: 1}, nil
}

// copyRecords is another schedd reader over the same records, failing on
// its own.
func copyRecords(r *records) *records {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := newRecords()
	for k, v := range r.recs {
		c.recs[k] = v
	}
	return c
}

// setFail makes r fail (nil: answer again).
func (r *records) setFail(err error) { r.mu.Lock(); r.fail = err; r.mu.Unlock() }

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

func (scimRecords) DisableUserRecord(context.Context, htcondor.UserRecordKind, string, string) (*htcondor.UserRecordActionResult, error) {
	return nil, errReadOnly
}

// keyAuthorizer accepts the bearer scim-key with scim:read.
type keyAuthorizer struct{}

func (keyAuthorizer) Authorize(r *http.Request) (*scim.Caller, *scim.Error) {
	if r.Header.Get("Authorization") != "Bearer scim-key" {
		return nil, &scim.Error{Status: http.StatusUnauthorized, Detail: "no credential"}
	}
	return &scim.Caller{Holder: "iri", Credential: "apikey:test", Read: true, Write: r.Header.Get("X-Test-Write") == "1"}, nil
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
// and active on ap2; carol, deleted through SCIM here and enabled on ap2,
// has no entry here and is suspended by this schedd's record.
func TestSCIMHandlerMultiAP(t *testing.T) {
	here, there := newRecords(), newRecords()
	here.disable("alice", "AP review")
	there.enable("alice")
	there.enable("bob")
	// carol was deleted through SCIM on this AP only: the record a DELETE
	// leaves, disabled and marked deleted, which this AP's member does not
	// serve.
	here.disable("carol", "Deleted by SCIM provisioning")
	here.recs["carol"].Ad.InsertAttrBool("ScimDeleted", true)
	there.enable("carol")
	dir := scim.NewMultiAPDirectory(scim.MultiAPConfig{Domain: "example.org", Members: func() []scim.Member {
		return []scim.Member{{Name: "ap.example.org", Records: scimRecords{here}}, {Name: "ap2.example.org", Records: scimRecords{there}}}
	}})
	client := realSCIM(t, dir)
	if inactive, err := client.InactiveUsers(ctx); err != nil || len(inactive) != 0 {
		t.Fatalf("active eq false lists %+v %v: alice is active on ap2", inactive, err)
	}
	sc := &SCIM{Client: client, ScheddName: "ap.example.org", Schedd: here.schedd()}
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
	if u, err := client.UserByName(ctx, "carol"); err != nil || u == nil || len(u.APs) != 1 {
		t.Fatalf("carol in SCIM: %+v %v, want an entry for ap2 only", u, err)
	}
	if err := c.Check(ctx, "carol"); !errors.As(err, &se) || se.Reason != "Deleted by SCIM provisioning" {
		t.Errorf("carol, deleted through SCIM here and enabled on ap2: %v", err)
	}
	other := &SCIM{Client: client, ScheddName: "ap2.example.org"}
	for _, u := range []string{"alice", "bob"} {
		if rec, err := other.Lookup(ctx, u); err != nil || !rec.Present || rec.Disabled {
			t.Errorf("%s on ap2: %+v %v", u, rec, err)
		}
	}
	if got := ch.list(); len(got) != 2 || got[0].User != "alice" || !got[0].Suspended || got[1].User != "carol" {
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

// scimDelete deletes the User id through the SCIM handler client reads.
func scimDelete(t *testing.T, client *HTTPClient, id string) {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, client.BaseURL+"/Users/"+id, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Test-Write", "1")
	resp, err := client.HTTP.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE /Users/%s: %s", id, resp.Status)
	}
}

// TestSCIMHandlerDeletedUser: a User deleted through golang-htcondor's
// SCIM handler is gone from SCIM (no User, not in active eq false) while
// its schedd record is disabled. The scim directory answers it from the
// schedd's record, suspended as the schedd directory has it. When the
// schedd cannot be read, the accounts SCIM has are still answered from
// SCIM past MaxStale and the others fail closed.
func TestSCIMHandlerDeletedUser(t *testing.T) {
	recs := newRecords()
	recs.enable("alice")
	recs.enable("bob")
	recs.disable("dave", "Account review")
	client := realSCIM(t, scim.NewAPDirectory(scim.APDirectoryConfig{Records: scimRecords{recs}, Domain: "example.org"}))
	scimDelete(t, client, "alice")
	if u, err := client.UserByName(ctx, "alice"); err != nil || u != nil {
		t.Fatalf("alice after DELETE: %+v %v", u, err)
	}
	if inactive, err := client.InactiveUsers(ctx); err != nil || len(inactive) != 1 || inactive[0].UserName != "dave" {
		t.Fatalf("active eq false after DELETE: %+v %v", inactive, err)
	}

	// Without the schedd, alice reads as absent: active.
	bare := &SCIM{Client: client}
	if rec, err := bare.Lookup(ctx, "alice"); err != nil || rec.Present || rec.Disabled {
		t.Errorf("alice without the schedd: %+v %v", rec, err)
	}

	// With it, the same answers as the schedd directory.
	direct := copyRecords(recs)
	sc := &SCIM{Client: client, Schedd: direct.schedd()}
	for _, b := range []Backend{direct.schedd(), sc} {
		dis, err := b.Disabled(ctx)
		if err != nil {
			t.Fatalf("%s: %v", b.Name(), err)
		}
		if len(dis) != 2 || dis["alice"] == "" || dis["dave"] != "Account review" {
			t.Errorf("%s Disabled: %v", b.Name(), dis)
		}
		if rec, err := b.Lookup(ctx, "alice"); err != nil || !rec.Present || !rec.Disabled || rec.Reason != dis["alice"] {
			t.Errorf("%s alice: %+v %v", b.Name(), rec, err)
		}
		if rec, err := b.Lookup(ctx, "nobody"); err != nil || rec.Present {
			t.Errorf("%s nobody: %+v %v", b.Name(), rec, err)
		}
	}

	for _, tc := range []struct {
		name string
		b    Backend
	}{
		{"scim", sc},
		{"scim with the fallback", &Fallback{Primary: sc, Secondary: direct.schedd()}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			direct.setFail(nil)
			clk := &clock{t: time.Unix(1800000000, 0)}
			c := newChecker(t, tc.b, clk, false, &changes{})
			var se *SuspendedError
			if err := c.Check(ctx, "alice"); !errors.As(err, &se) || se.Reason == "" {
				t.Fatalf("alice, deleted through SCIM: %v", err)
			}
			if err := c.Check(ctx, "bob"); err != nil {
				t.Fatalf("bob: %v", err)
			}
			direct.setFail(errors.New("schedd down"))
			clk.add(120 * time.Second)
			if err := c.Check(ctx, "alice"); !suspended(err) {
				t.Errorf("alice within MaxStale: %v", err)
			}
			if err := c.Check(ctx, "nobody"); err != nil {
				t.Errorf("nobody within MaxStale: %v", err)
			}
			clk.add(time.Second)
			if err := c.Check(ctx, "bob"); err != nil {
				t.Errorf("bob, in SCIM, past MaxStale: %v", err)
			}
			if err := c.Check(ctx, "dave"); !suspended(err) {
				t.Errorf("dave, inactive in SCIM, past MaxStale: %v", err)
			}
			for _, u := range []string{"alice", "nobody"} {
				if err := c.Check(ctx, u); !errors.Is(err, ErrUnavailable) {
					t.Errorf("%s, not in SCIM, past MaxStale: %v", u, err)
				}
			}
			direct.setFail(nil)
			clk.add(31 * time.Second)
			if err := c.Check(ctx, "alice"); !suspended(err) {
				t.Errorf("alice with the schedd back: %v", err)
			}
		})
	}
}
