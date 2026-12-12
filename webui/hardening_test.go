package webui

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bbockelm/htcondor-iri/iri"
	"github.com/bbockelm/htcondor-iri/principal"
	"github.com/bbockelm/htcondor-iri/test/webui/fakecompute"
)

// rewriteMapfile replaces the provider's mapfile, dated ahead so the
// provider rereads it.
func (e *env) rewriteMapfile(lines string) {
	e.t.Helper()
	if err := os.WriteFile(e.mapfile, []byte(lines), 0o600); err != nil {
		e.t.Fatal(err)
	}
	future := time.Now().Add(time.Hour)
	if err := os.Chtimes(e.mapfile, future, future); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) mapLine(sub, user string) string {
	return "SCITOKENS \"" + e.iss.URL() + "," + sub + "\" " + user + "\n"
}

// TestMintMapsAgain: every token mint maps the login again; a login that
// no longer maps, or maps to another account, ends the session.
func TestMintMapsAgain(t *testing.T) {
	e := newAPIEnv(t)
	alice, bob := e.browser(), e.browser()
	alice.login("alice-sub", "")
	bob.login("bob-sub", "")
	atok := alice.token()
	status := "/api/v2/compute/status/" + e.res + "/1.0"
	if code, _ := e.api("GET", status, atok, nil, nil); code != http.StatusNotFound {
		t.Fatalf("alice's token: %d", code)
	}
	// alice's line is withdrawn; bob's now maps to another account.
	e.rewriteMapfile(e.mapLine("bob-sub", "robert") + e.mapLine("ops-sub", "ops"))
	if code, out := alice.post("/web/api/token", nil, alice.csrf()); code != http.StatusUnauthorized || out["error"] != "session_ended" {
		t.Errorf("mint after the mapping was withdrawn: %d %v", code, out)
	}
	if alice.session().LoggedIn {
		t.Error("alice's session survived")
	}
	if code, _ := e.api("GET", status, atok, nil, nil); code != http.StatusUnauthorized {
		t.Errorf("alice's earlier token after her session ended: %d", code)
	}
	if code, _ := bob.post("/web/api/token", nil, bob.csrf()); code != http.StatusUnauthorized {
		t.Errorf("mint for a login that maps to another account now: %d", code)
	}
	if bob.session().LoggedIn {
		t.Error("bob's session survived a mapping to another account")
	}
}

// TestWebRoutesMapAgain: the web routes map the login again after
// remapInterval.
func TestWebRoutesMapAgain(t *testing.T) {
	now := time.Unix(1700001000, 0)
	e := newEnv(t, func(o *Options) { o.Now = func() time.Time { return now } })
	alice := e.browser()
	alice.login("alice-sub", "")
	e.rewriteMapfile(e.mapLine("bob-sub", "bob"))
	if code := alice.getJSON("/web/api/activity", nil); code != http.StatusOK {
		t.Fatalf("within the interval: %d", code)
	}
	now = now.Add(remapInterval)
	if code := alice.getJSON("/web/api/activity", nil); code != http.StatusUnauthorized {
		t.Errorf("after the interval: %d", code)
	}
	if alice.session().LoggedIn {
		t.Error("session survived")
	}
}

// TestSessionsLoadedMapAgain: a session read from the file is mapped
// again at its first use.
func TestSessionsLoadedMapAgain(t *testing.T) {
	e := newEnv(t)
	alice := e.browser()
	alice.login("alice-sub", "")
	e.rewriteMapfile(e.mapLine("bob-sub", "bob"))
	e.restart()
	if code := alice.getJSON("/web/api/activity", nil); code != http.StatusUnauthorized {
		t.Errorf("a loaded session whose login no longer maps: %d", code)
	}
}

func TestRevokeUser(t *testing.T) {
	e := newAPIEnv(t)
	a1, a2, bob := e.browser(), e.browser(), e.browser()
	a1.login("alice-sub", "")
	a2.login("alice-sub", "")
	bob.login("bob-sub", "")
	tok := a1.token()
	if n := e.srv.RevokeUser("alice"); n != 2 {
		t.Errorf("revoked %d sessions, want 2", n)
	}
	if a1.session().LoggedIn || a2.session().LoggedIn {
		t.Error("a session of alice survived")
	}
	if code, _ := e.api("GET", "/api/v2/compute/status/"+e.res+"/1.0", tok, nil, nil); code != http.StatusUnauthorized {
		t.Errorf("alice's token after the revoke: %d", code)
	}
	if !bob.session().LoggedIn {
		t.Error("bob's session ended")
	}
	e.restart()
	if a1.session().LoggedIn {
		t.Error("the revoke did not reach the session file")
	}
	if n := e.srv.RevokeUser("nobody"); n != 0 {
		t.Errorf("revoked %d sessions of nobody", n)
	}
}

func TestEmptyCSRFRefused(t *testing.T) {
	e := newAPIEnv(t)
	alice := e.browser()
	alice.login("alice-sub", "")
	sess, _ := e.srv.sessions.get(&http.Request{Header: http.Header{"Cookie": {sessionCookie + "=" + alice.cookies[sessionCookie].Value}}})
	sess.csrf = ""
	h := http.Header{"X-Csrf-Token": {""}, "Origin": {e.http.URL}}
	if code, _ := alice.post("/web/api/token", nil, h); code != http.StatusForbidden {
		t.Errorf("mint with an empty CSRF token: %d", code)
	}
	if code, _ := alice.post("/logout", nil, h); code != http.StatusForbidden {
		t.Errorf("logout with an empty CSRF token: %d", code)
	}
}

// TestTestJobChargedWhenAccepted: refused test jobs do not count against
// the limit.
func TestTestJobChargedWhenAccepted(t *testing.T) {
	e := newAPIEnv(t)
	alice := e.browser()
	alice.login("alice-sub", "")
	tok := alice.token()
	launch := "/api/v2/compute/job/" + e.res
	test := http.Header{iri.TestJobHeader: {"1"}}
	broke := map[string]any{"name": "x", "executable": "/bin/true", "attributes": map[string]any{"account": fakecompute.NoAllocation}}
	for range iri.TestJobBurst + 2 {
		if code, _ := e.api("POST", launch, tok, broke, test); code != http.StatusForbidden {
			t.Fatalf("no allocation: %d", code)
		}
	}
	for i := range iri.TestJobBurst {
		if code, _ := e.api("POST", launch, tok, hello, test); code != http.StatusOK {
			t.Fatalf("test job %d after refusals: %d", i, code)
		}
	}
	if code, _ := e.api("POST", launch, tok, hello, test); code != http.StatusTooManyRequests {
		t.Errorf("over the limit: %d", code)
	}
}

// syncBuffer is a log destination tests read.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *syncBuffer) String() string { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

// TestSessionCallsMarkedInTheAccessLog: an API call with a session token
// says so in the access log.
func TestSessionCallsMarkedInTheAccessLog(t *testing.T) {
	e := newAPIEnv(t)
	var buf syncBuffer
	e.http.Config.Handler = e.srv.Mount(iri.New(iri.Deps{
		Catalog:        e.catalog,
		Authenticators: []principal.Authenticator{e.srv.SessionTokens(), e.srv.o.Login.Provider},
		Compute:        e.compute,
		Logger:         slog.New(slog.NewTextHandler(io.MultiWriter(&buf), nil)),
	}))
	alice := e.browser()
	alice.login("alice-sub", "")
	tok := alice.token()
	e.api("GET", "/api/v2/compute/status/"+e.res+"/1.0", tok, nil, nil)
	sid := sidOf(t, tok)
	line := ""
	for _, l := range strings.Split(buf.String(), "\n") {
		if strings.Contains(l, "msg=access") && strings.Contains(l, "compute/status") {
			line = l
		}
	}
	if !strings.Contains(line, "via=web-session") || !strings.Contains(line, "session="+sid[:12]) || !strings.Contains(line, "principal=alice") {
		t.Errorf("access log line: %q", line)
	}
	if strings.Contains(buf.String(), tok) {
		t.Error("the token is in the log")
	}
}

// TestTestJobLimitUnderConcurrency: parallel test jobs past the limit
// are refused; exactly the burst is accepted.
func TestTestJobLimitUnderConcurrency(t *testing.T) {
	e := newAPIEnv(t)
	alice := e.browser()
	alice.login("alice-sub", "")
	tok := alice.token()
	launch := "/api/v2/compute/job/" + e.res
	test := http.Header{iri.TestJobHeader: {"1"}}
	var wg sync.WaitGroup
	var mu sync.Mutex
	codes := map[int]int{}
	for range 30 {
		wg.Go(func() {
			code, _ := e.api("POST", launch, tok, hello, test)
			mu.Lock()
			codes[code]++
			mu.Unlock()
		})
	}
	wg.Wait()
	if codes[http.StatusOK] != iri.TestJobBurst || codes[http.StatusTooManyRequests] != 30-iri.TestJobBurst {
		t.Errorf("answers %v, want %d accepted and the rest 429", codes, iri.TestJobBurst)
	}
}
