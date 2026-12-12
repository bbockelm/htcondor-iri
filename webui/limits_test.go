package webui

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
)

// TestLoginsKeepNoServerState: logins in progress live in their cookies,
// so any number can be started and none pushes out another.
func TestLoginsKeepNoServerState(t *testing.T) {
	e := newEnv(t)
	first := e.browser()
	resp := first.do("GET", "/login", nil)
	authz := resp.Header.Get("Location")
	const n = 12000
	for i := range n {
		w := httptest.NewRecorder()
		e.srv.ServeHTTP(w, httptest.NewRequest("GET", "/login?next=/admin", nil))
		if w.Code != http.StatusFound {
			t.Fatalf("login %d: %d", i, w.Code)
		}
	}
	if got := first.callback(first.authorize(authz, "alice-sub", "allow")); got != "/activity" {
		t.Fatalf("the first login, after %d more: %q", n, got)
	}
	if !first.session().LoggedIn {
		t.Fatal("the first login did not finish")
	}
}

func TestLoginExpires(t *testing.T) {
	now := time.Unix(1700001000, 0)
	e := newEnv(t, func(o *Options) { o.Now = func() time.Time { return now } })
	b := e.browser()
	cb := b.authorize(b.do("GET", "/login", nil).Header.Get("Location"), "alice-sub", "allow")
	now = now.Add(pendingLifetime + time.Second)
	if got := b.callback(cb); got != "/?login_error=expired" {
		t.Errorf("a login finished after %v: %q", pendingLifetime, got)
	}
	if b.session().LoggedIn {
		t.Error("logged in")
	}
}

func TestLoginNextBounded(t *testing.T) {
	e := newEnv(t)
	long := "/docs/" + strings.Repeat("x", maxNext)
	b := e.browser()
	if got := b.login("alice-sub", long); got != "/activity" {
		t.Errorf("next of %d bytes: %q", len(long), got)
	}
	edge := "/docs/" + strings.Repeat("y", maxNext-len("/docs/"))
	b = e.browser()
	resp := b.do("GET", "/login?next="+url.QueryEscape(edge), nil)
	if n := len(b.cookies[loginCookie].Value); n > 3800 {
		t.Errorf("login cookie of %d bytes with the longest next", n)
	}
	if got := b.callback(b.authorize(resp.Header.Get("Location"), "alice-sub", "allow")); got != edge {
		t.Errorf("next of %d bytes not kept", len(edge))
	}
}

func TestOrigin(t *testing.T) {
	for in, want := range map[string]string{
		"https://IRI.Example.ORG":      "https://iri.example.org",
		"https://iri.example.org:443":  "https://iri.example.org",
		"https://iri.example.org:8443": "https://iri.example.org:8443",
		"http://LOCALHOST:80":          "http://localhost",
		"http://localhost:8080":        "http://localhost:8080",
		"HTTPS://[::1]:443":            "https://[::1]",
		"https://[::1]:9443":           "https://[::1]:9443",
	} {
		u, _ := url.Parse(in)
		if got := origin(u); got != want {
			t.Errorf("origin(%s) = %s, want %s", in, got, want)
		}
	}
}

// TestLogoutOriginNormalized: a public URL with an upper-case host and
// the default port matches the Origin a browser sends.
func TestLogoutOriginNormalized(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.PublicURL = "https://IRI.Test:443" })
	b := e.browser()
	b.login("alice-sub", "")
	csrf := b.session().CSRFToken
	if resp := b.do("POST", "/logout", http.Header{"X-Csrf-Token": {csrf}, "Origin": {"https://iri.test:8443"}}); resp.StatusCode != http.StatusForbidden {
		t.Errorf("another port: %s", resp.Status)
	}
	if resp := b.do("POST", "/logout", http.Header{"X-Csrf-Token": {csrf}, "Origin": {"https://iri.test"}}); resp.StatusCode != http.StatusNoContent {
		t.Errorf("the browser's Origin: %s", resp.Status)
	}
}

func TestHSTS(t *testing.T) {
	plain := newEnv(t)
	if h := plain.browser().do("GET", "/", nil).Header.Get("Strict-Transport-Security"); h != "" {
		t.Errorf("HSTS over http: %q", h)
	}
	tls := newEnv(t, func(o *Options) { o.PublicURL = "https://iri.test" })
	for _, p := range []string{"/", "/web/api/session", "/login"} {
		if h := tls.browser().do("GET", p, nil).Header.Get("Strict-Transport-Security"); !strings.HasPrefix(h, "max-age=") {
			t.Errorf("%s: HSTS %q", p, h)
		}
	}
}

// deletedTaskAd is alice's task 95.0, deleted.
func deletedTaskAd() string {
	return taskAd("alice", 95, 4, 0, "view", "/home/alice/gone.txt", "deleted content") + "\nIriTaskDeleted = true"
}

func TestDeletedTaskNotFound(t *testing.T) {
	e := newEnv(t)
	e.mirror.ads[tableJobs] = append(e.mirror.ads[tableJobs], deletedTaskAd())
	e.mirror.ads[tableHistory] = append(e.mirror.ads[tableHistory], deletedTaskAd())
	b := e.browser()
	b.login("alice-sub", "")
	resp := b.do("GET", "/web/api/activity/task/95.0"+nonce, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("deleted task: %s", resp.Status)
	}
	var got activityResponse
	b.getJSON("/web/api/activity", &got)
	if slices.Contains(ids(got.Rows), "95.0"+nonce) {
		t.Error("deleted task listed")
	}
	if len(got.Rows) != 4 {
		t.Fatalf("%d rows", len(got.Rows))
	}
	for _, c := range e.mirror.constraints() {
		if !strings.Contains(c, "IriTaskDeleted =!= true") {
			t.Errorf("constraint without the deleted clause: %q", c)
		}
	}
}

// TestHistoryWindowByExit: history is chosen by when a job left the
// queue, not when it was submitted.
func TestHistoryWindowByExit(t *testing.T) {
	e := newEnv(t)
	day := int64(86400)
	now := int64(1700001000)
	old := func(cluster int, qdate, left int64, extra string) string {
		ad := jobAd("alice", cluster, 4, 0, "w"+itoa(cluster))
		ad = strings.Replace(ad, "QDate = "+itoa(1700000000+cluster), "QDate = "+itoa(int(qdate)), 1)
		ad = strings.Replace(ad, "EnteredCurrentStatus = 1700000100", "EnteredCurrentStatus = "+itoa(int(left)), 1)
		return ad + extra
	}
	e.mirror.ads[tableHistory] = []string{
		old(80, now-20*day, now-day, ""),                                              // submitted long ago, left yesterday
		old(81, now-20*day, now-day, "\nEnteredHistoryTime = "+itoa(int(now-day))),    // the same, with the archive time
		old(82, now-30*day, now-20*day, ""),                                           // left 20 days ago
		old(83, now-30*day, now-day, "\nEnteredHistoryTime = "+itoa(int(now-20*day))), // archived 20 days ago
	}
	b := e.browser()
	b.login("alice-sub", "")
	var got activityResponse
	b.getJSON("/web/api/activity", &got)
	hist := []string{}
	for _, r := range got.Rows {
		if !r.InQueue {
			hist = append(hist, r.ID)
		}
	}
	slices.Sort(hist)
	if !slices.Equal(hist, []string{"80.0", "81.0"}) {
		t.Errorf("history %v, want the jobs that left within the window", hist)
	}
}

// newestMirror is a fakeMirror that also answers Newest.
type newestMirror struct {
	*fakeMirror
	newest int
}

func (m *newestMirror) Newest(ctx context.Context, table, constraint string, attrs []string, orderAttr string, k int) ([]*classad.ClassAd, error) {
	m.newest++
	ads, err := m.Query(ctx, table, constraint, attrs, 0)
	if err != nil {
		return nil, err
	}
	key := func(ad *classad.ClassAd) float64 { v, _ := ad.EvaluateAttrNumber(orderAttr); return v }
	slices.SortFunc(ads, func(x, y *classad.ClassAd) int { return int(key(y) - key(x)) })
	return ads[:min(k, len(ads))], nil
}

func TestTruncated(t *testing.T) {
	for _, ordered := range []bool{false, true} {
		e := newEnv(t)
		var nm *newestMirror
		if ordered {
			nm = &newestMirror{fakeMirror: e.mirror}
			e = newEnv(t, func(o *Options) { o.Mirror = nm })
			nm.ads = e.mirror.ads
		}
		e.srv.act.limit = 2
		b := e.browser()
		b.login("alice-sub", "")
		var got struct {
			activityResponse
			Truncated bool `json:"truncated"`
		}
		b.getJSON("/web/api/activity", &got)
		if !got.Truncated {
			t.Errorf("ordered=%v: not marked truncated", ordered)
		}
		// The queue holds 4 ads, 2 of alice's; the newest 2 by QDate are
		// 104 ("Alice") and 103 (alice's task).
		q := []string{}
		for _, r := range got.Rows {
			if r.InQueue {
				q = append(q, r.ID)
			}
		}
		if !slices.Equal(q, []string{"103.0" + nonce}) {
			t.Errorf("ordered=%v: queue rows %v, want the newest of those read", ordered, q)
		}
		if ordered && nm.newest == 0 {
			t.Error("the mirror's ordering was not used")
		}

		ops := e.browser()
		ops.login("ops-sub", "")
		var ov struct {
			Activity summary `json:"activity"`
		}
		ops.getJSON("/web/api/admin/overview", &ov)
		if !ov.Activity.Truncated {
			t.Errorf("ordered=%v: admin overview not marked truncated", ordered)
		}
	}
	// Within the limit: not truncated.
	e := newEnv(t)
	b := e.browser()
	b.login("alice-sub", "")
	var got map[string]any
	b.getJSON("/web/api/activity", &got)
	if got["truncated"] != false {
		t.Errorf("truncated = %v", got["truncated"])
	}
}

// TestSessionCapPerUser: an account's sessions are bounded; a new one
// ends that account's oldest and no one else's.
func TestSessionCapPerUser(t *testing.T) {
	e := newEnv(t)
	bob := e.browser()
	bob.login("bob-sub", "")
	var alices []*browser
	for range maxSessionsPerUser + 1 {
		b := e.browser()
		b.login("alice-sub", "")
		alices = append(alices, b)
	}
	if alices[0].session().LoggedIn {
		t.Error("alice's oldest session survived the cap")
	}
	for i, b := range alices[1:] {
		if !b.session().LoggedIn {
			t.Errorf("alice's session %d ended", i+1)
		}
	}
	if !bob.session().LoggedIn {
		t.Error("bob's session ended")
	}
	if n := len(e.srv.sessions.byUser["alice"]); n != maxSessionsPerUser {
		t.Errorf("alice has %d sessions", n)
	}
}

func TestSessionPurge(t *testing.T) {
	now := time.Unix(1700001000, 0)
	e := newEnv(t, func(o *Options) {
		o.SessionLifetime = time.Hour
		o.Now = func() time.Time { return now }
	})
	e.browser().login("alice-sub", "")
	e.browser().login("bob-sub", "")
	now = now.Add(30 * time.Minute)
	keep := e.browser()
	keep.login("bob-sub", "")
	now = now.Add(31 * time.Minute)
	e.srv.sessions.purge()
	if n := len(e.srv.sessions.m); n != 1 {
		t.Errorf("%d sessions after the purge, want 1", n)
	}
	if len(e.srv.sessions.byUser["alice"]) != 0 || len(e.srv.sessions.byUser["bob"]) != 1 {
		t.Errorf("by user: %v", e.srv.sessions.byUser)
	}
	if n := len(readSessionFile(t, e).Sessions); n != 1 {
		t.Errorf("%d sessions in the file after the purge", n)
	}
	if !keep.session().LoggedIn {
		t.Error("the live session was purged")
	}
}

func readSessionFile(t *testing.T, e *env) sessionFile {
	t.Helper()
	raw, err := os.ReadFile(e.srv.o.SessionFile)
	if err != nil {
		t.Fatal(err)
	}
	var f sessionFile
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	return f
}

// restart replaces e's server with a new one on the same options, as a
// restarted process would be.
func (e *env) restart() {
	e.t.Helper()
	e.srv.Close()
	srv, err := New(e.srv.o)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(srv.Close)
	e.srv = srv
	e.http.Config.Handler = srv.Mount(http.NotFoundHandler())
}

func TestSessionsSurviveRestart(t *testing.T) {
	now := time.Unix(1700001000, 0)
	e := newEnv(t, func(o *Options) {
		o.SessionLifetime = time.Hour
		o.Now = func() time.Time { return now }
	})
	alice, bob, ops := e.browser(), e.browser(), e.browser()
	alice.login("alice-sub", "")
	bob.login("bob-sub", "")
	now = now.Add(30 * time.Minute)
	ops.login("ops-sub", "")
	before := alice.session()

	// bob logs out.
	csrf := bob.session().CSRFToken
	bobCookie := *bob.cookies[sessionCookie]
	if resp := bob.do("POST", "/logout", http.Header{"X-Csrf-Token": {csrf}}); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("logout: %s", resp.Status)
	}
	bob.cookies[sessionCookie] = &bobCookie

	// The file holds hashes, never the cookie values, and is private.
	raw, err := os.ReadFile(e.srv.o.SessionFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range []*browser{alice, ops} {
		if strings.Contains(string(raw), b.cookies[sessionCookie].Value) {
			t.Fatal("the session file holds a cookie value")
		}
	}
	if fi, _ := os.Stat(e.srv.o.SessionFile); fi.Mode().Perm() != 0o600 {
		t.Errorf("session file mode %v", fi.Mode())
	}

	e.restart()
	after := alice.session()
	if !after.LoggedIn || after.User != "alice" || after.Provider != "stub" || after.CSRFToken != before.CSRFToken {
		t.Errorf("alice after the restart: %+v, before %+v", after, before)
	}
	if code := alice.getJSON("/web/api/activity", nil); code != http.StatusOK {
		t.Errorf("alice's activity after the restart: %d", code)
	}
	if !ops.session().Admin {
		t.Error("ops is no longer an admin after the restart")
	}
	if bob.session().LoggedIn {
		t.Error("bob's logout did not survive the restart")
	}

	// alice's session expires while the server is down; ops's does not.
	now = now.Add(31 * time.Minute)
	e.restart()
	if alice.session().LoggedIn {
		t.Error("an expired session was loaded")
	}
	if !ops.session().LoggedIn {
		t.Error("ops's live session was lost")
	}
	if n := len(e.srv.sessions.m); n != 1 {
		t.Errorf("%d sessions loaded, want 1", n)
	}
}

func TestSessionFileUnreadable(t *testing.T) {
	e := newEnv(t)
	if err := os.WriteFile(e.srv.o.SessionFile, []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.restart()
	b := e.browser()
	b.login("alice-sub", "")
	if !b.session().LoggedIn {
		t.Fatal("no login with a damaged session file")
	}
	if n := len(readSessionFile(t, e).Sessions); n != 1 {
		t.Errorf("the damaged file was not replaced: %d sessions", n)
	}
}
