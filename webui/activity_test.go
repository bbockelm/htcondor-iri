package webui

import (
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
)

type activityResponse struct {
	User string `json:"user"`
	Rows []Row  `json:"rows"`
}

func ids(rows []Row) []string {
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.ID)
	}
	slices.Sort(out)
	return out
}

const nonce = "-0123456789abcdef0123456789abcdef"

// TestActivityIsTheUsersOwn: the mirror answers with every user's ads,
// whatever the constraint; the page still shows only the user's own, and
// the constraint it sent selects them too.
func TestActivityIsTheUsersOwn(t *testing.T) {
	e := newEnv(t)
	b := e.browser()
	if code := b.getJSON("/web/api/activity", nil); code != http.StatusUnauthorized {
		t.Fatalf("logged out: %d", code)
	}
	b.login("alice-sub", "")
	var got activityResponse
	if code := b.getJSON("/web/api/activity", &got); code != http.StatusOK {
		t.Fatalf("activity: %d", code)
	}
	want := []string{"101.0", "103.0" + nonce, "90.0", "92.0" + nonce}
	if g := ids(got.Rows); !slices.Equal(g, want) {
		t.Fatalf("alice sees %v, want %v", g, want)
	}
	for _, r := range got.Rows {
		if r.Owner != "alice" {
			t.Errorf("row %s of %q", r.ID, r.Owner)
		}
	}
	// Newest first.
	if got.Rows[0].ID != "103.0"+nonce {
		t.Errorf("first row %s", got.Rows[0].ID)
	}
	byID := map[string]Row{}
	for _, r := range got.Rows {
		byID[r.ID] = r
	}
	if r := byID["90.0"]; r.State != "failed" || r.ExitCode == nil || *r.ExitCode != 3 || r.InQueue || r.Name != "alice-failed" || r.Resource != "pool" {
		t.Errorf("job 90.0: %+v", r)
	}
	if r := byID["92.0"+nonce]; r.Kind != "task" || r.Operation != "view" || r.Path != "/home/alice/secret.txt" || r.Result != "alice's file content" {
		t.Errorf("task 92.0: %+v", r)
	}
	cons := e.mirror.constraints()
	if len(cons) != 2 {
		t.Fatalf("%d queries, want 2 (queue and history)", len(cons))
	}
	for _, c := range cons {
		if !strings.HasPrefix(c, `Owner == "alice" && `) || !strings.Contains(c, "RoutedFromJobId =?= undefined") || !strings.Contains(c, "IriTaskDeleted =!= true") {
			t.Errorf("constraint %q", c)
		}
	}
	if !strings.Contains(cons[1], "EnteredHistoryTime") || strings.Contains(cons[1], "QDate") {
		t.Errorf("history constraint has no window: %q", cons[1])
	}

	// bob sees only his.
	bob := e.browser()
	bob.login("bob-sub", "")
	got = activityResponse{}
	bob.getJSON("/web/api/activity", &got)
	if g := ids(got.Rows); !slices.Equal(g, []string{"102.0", "91.0", "93.0" + nonce, "94.0" + nonce}) {
		t.Errorf("bob sees %v", g)
	}
}

func TestDetailIsTheUsersOwn(t *testing.T) {
	e := newEnv(t)
	alice, bob := e.browser(), e.browser()
	alice.login("alice-sub", "")
	bob.login("bob-sub", "")

	var d Detail
	if code := alice.getJSON("/web/api/activity/task/92.0"+nonce, &d); code != http.StatusOK {
		t.Fatalf("alice's own task: %d", code)
	}
	if d.Output != "alice's file content" || d.Owner != "alice" {
		t.Errorf("detail: %+v", d)
	}
	if code := alice.getJSON("/web/api/activity/job/90.0", &d); code != http.StatusOK || d.Name != "alice-failed" {
		t.Errorf("alice's own job: %d %+v", code, d.Row)
	}

	for _, p := range []string{
		"/web/api/activity/task/92.0" + nonce, // alice's
		"/web/api/activity/job/90.0",          // alice's
		"/web/api/activity/job/101.0",         // alice's, in the queue
		"/web/api/activity/job/104.0",         // "Alice"'s
		"/web/api/activity/job/92.0",          // a task, asked for as a job
		"/web/api/activity/job/999.0",         // nobody's
		"/web/api/activity/job/x",
		"/web/api/activity/task/93.0",        // bob's task without its nonce
		"/web/api/activity/thing/91.0",       // no such kind
		"/web/api/activity/job/91.0junk",     // trailing garbage
		"/web/api/activity/job/-1.0",         // negative
		"/web/api/activity/job/91.0%2F..%2F", // encoded traversal
	} {
		resp := bob.do("GET", p, nil)
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("bob GET %s: %s", p, resp.Status)
		}
		if strings.Contains(string(body), "alice") {
			t.Errorf("bob GET %s: answer names alice: %s", p, body)
		}
	}
	if code := bob.getJSON("/web/api/activity/task/93.0"+nonce, nil); code != http.StatusOK {
		t.Errorf("bob's own task: %d", code)
	}
}

func TestActivityWithoutMirror(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Mirror = nil })
	b := e.browser()
	b.login("alice-sub", "")
	if code := b.getJSON("/web/api/activity", nil); code != http.StatusServiceUnavailable {
		t.Errorf("no mirror: %d", code)
	}
	e2 := newEnv(t)
	e2.mirror.fails = true
	b2 := e2.browser()
	b2.login("alice-sub", "")
	if code := b2.getJSON("/web/api/activity", nil); code != http.StatusServiceUnavailable {
		t.Errorf("failing mirror: %d", code)
	}
}

type overview struct {
	Activity summary           `json:"activity"`
	Health   []Check           `json:"health"`
	Errors   map[string]string `json:"errors"`
}

func TestAdmin(t *testing.T) {
	e := newEnv(t)
	anon := e.browser()
	alice := e.browser()
	alice.login("alice-sub", "")
	for _, p := range []string{"/web/api/admin/overview", "/web/api/admin/activity", "/web/api/admin/activity?user=bob"} {
		if code := anon.getJSON(p, nil); code != http.StatusUnauthorized {
			t.Errorf("logged out %s: %d", p, code)
		}
		resp := alice.do("GET", p, nil)
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("non-admin %s: %s", p, resp.Status)
		}
		if strings.Contains(string(body), "bob") {
			t.Errorf("non-admin %s: answer names bob: %s", p, body)
		}
	}
	if alice.session().Admin {
		t.Error("alice reported as admin")
	}

	ops := e.browser()
	ops.login("ops-sub", "")
	if !ops.session().Admin {
		t.Fatal("ops not reported as admin")
	}
	var ov overview
	if code := ops.getJSON("/web/api/admin/overview", &ov); code != http.StatusOK {
		t.Fatalf("overview: %d", code)
	}
	users := map[string]userCounts{}
	for _, u := range ov.Activity.Users {
		users[u.User] = u
	}
	if users["alice"].Jobs != 2 || users["alice"].Tasks != 2 || users["bob"].Jobs != 2 || users["bob"].Tasks != 2 || users["Alice"].Jobs != 1 {
		t.Errorf("per-user counts: %+v", ov.Activity.Users)
	}
	if ov.Activity.Total != 9 {
		t.Errorf("total %d, want 9", ov.Activity.Total)
	}
	var failures []string
	for _, r := range ov.Activity.RecentFailures {
		failures = append(failures, r.ID)
	}
	slices.Sort(failures)
	if !slices.Equal(failures, []string{"90.0", "94.0" + nonce}) {
		t.Errorf("recent failures %v", failures)
	}

	var all activityResponse
	ops.getJSON("/web/api/admin/activity?user=bob", &all)
	if g := ids(all.Rows); !slices.Equal(g, []string{"102.0", "91.0", "93.0" + nonce, "94.0" + nonce}) {
		t.Errorf("admin view of bob: %v", g)
	}
	for _, r := range all.Rows {
		switch {
		case r.Owner != "bob":
			t.Errorf("admin view of bob has %q's %s", r.Owner, r.ID)
		case r.ID == "93.0"+nonce && r.Result != "":
			t.Errorf("a successful task's result is shown to the admin: %q", r.Result)
		case r.ID == "94.0"+nonce && r.Result != "Error: permission denied":
			t.Errorf("a failed task's error is not shown: %q", r.Result)
		}
	}
	all = activityResponse{}
	ops.getJSON("/web/api/admin/activity", &all)
	if len(all.Rows) != 9 {
		t.Errorf("admin view of everyone: %d rows", len(all.Rows))
	}
	// The admin's own activity page is still the admin's own.
	all = activityResponse{}
	ops.getJSON("/web/api/activity", &all)
	if len(all.Rows) != 0 {
		t.Errorf("ops's own activity shows %d rows of others", len(all.Rows))
	}
}

func TestAdminPartFails(t *testing.T) {
	e := newEnv(t)
	e.mirror.fails = true
	ops := e.browser()
	ops.login("ops-sub", "")
	var ov overview
	if code := ops.getJSON("/web/api/admin/overview", &ov); code != http.StatusOK {
		t.Fatalf("overview: %d", code)
	}
	if ov.Errors["activity"] != "unavailable" {
		t.Errorf("errors: %v", ov.Errors)
	}
}

func TestResultSummary(t *testing.T) {
	m := func(v any) *map[string]any { return &map[string]any{"output": v} }
	long := strings.Repeat("x", 300)
	for _, c := range []struct {
		res     *map[string]any
		inQueue bool
		status  string
		want    string
	}{
		{m("one\n  two"), false, "completed", "one two"},
		{m(long), false, "completed", long[:200] + "…"},
		{m([]any{1, 2, 3}), false, "completed", "3 entries"},
		{m(map[string]any{"a": 1}), false, "completed", `{"a":1}`},
		{m(map[string]any{"content": "hello\n", "start_position": 0}), false, "completed", "hello"},
		{nil, true, "active", ""},
		{nil, true, "completed", "(result not read yet)"},
		{nil, false, "failed", "(result no longer available)"},
	} {
		if got := resultSummary(c.res, c.inQueue, c.status); got != c.want {
			t.Errorf("resultSummary(%v) = %q, want %q", c.res, got, c.want)
		}
	}
}
