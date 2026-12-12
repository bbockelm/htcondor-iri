package webui

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/bbockelm/htcondor-iri/iri"
	"github.com/bbockelm/htcondor-iri/principal"
	"github.com/bbockelm/htcondor-iri/test/tokenissuer"
)

var hello = map[string]any{"name": "hello", "executable": "/bin/echo", "arguments": []string{"hi"}}

func TestSessionToken(t *testing.T) {
	e := newAPIEnv(t)
	alice := e.browser()
	alice.login("alice-sub", "")
	code, out := alice.post("/web/api/token", nil, alice.csrf())
	if code != http.StatusOK || out["user"] != "alice" || out["token_type"] != "Bearer" {
		t.Fatalf("mint: %d %v", code, out)
	}
	tok := out["access_token"].(string)
	parsed, err := jwt.ParseSigned(tok, []jose.SignatureAlgorithm{jose.ES256})
	if err != nil {
		t.Fatal(err)
	}
	var c tokenClaims
	_ = parsed.UnsafeClaimsWithoutVerification(&c)
	if c.Issuer != e.http.URL+"/web-session" || len(c.Audience) != 1 || c.Audience[0] != e.http.URL || c.Subject != "alice" ||
		c.Expiry.Time().Sub(c.IssuedAt.Time()) != tokenLifetime || c.SID == "" || strings.Contains(tok, alice.cookies[sessionCookie].Value) {
		t.Errorf("claims %+v", c)
	}
	if int64(out["expires_at"].(float64)) != c.Expiry.Time().Unix() {
		t.Errorf("expires_at %v", out["expires_at"])
	}

	// The API takes it, as alice and nothing more.
	launch := "/api/v2/compute/job/" + e.res
	if code, out := e.api("POST", launch, tok, hello, nil); code != http.StatusOK {
		t.Fatalf("launch: %d %v", code, out)
	}
	if j := e.compute.Jobs()[0]; j.Owner != "alice" || j.Test {
		t.Errorf("job %+v", j)
	}
	// It is not a session cookie: the web routes do not take it.
	req, _ := http.NewRequest("GET", e.http.URL+"/web/api/activity", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	if resp, _ := http.DefaultClient.Do(req); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("a session token on /web/api: %s", resp.Status)
	}
}

func TestSessionTokenRefused(t *testing.T) {
	now := time.Unix(1700001000, 0)
	e := newAPIEnv(t, func(o *Options) { o.Now = func() time.Time { return now } })
	alice := e.browser()
	alice.login("alice-sub", "")
	if code, _ := alice.post("/web/api/token", nil, nil); code != http.StatusForbidden {
		t.Errorf("mint without the CSRF token: %d", code)
	}
	if code, _ := alice.post("/web/api/token", nil, http.Header{"X-Csrf-Token": alice.csrf()["X-Csrf-Token"], "Origin": {"https://evil.example.com"}}); code != http.StatusForbidden {
		t.Errorf("mint from another origin: %d", code)
	}
	if code, _ := e.browser().post("/web/api/token", nil, nil); code != http.StatusUnauthorized {
		t.Errorf("mint logged out: %d", code)
	}
	status := "/api/v2/compute/status/" + e.res + "/1.0"
	ok := func(tok string) int { code, _ := e.api("GET", status, tok, nil, nil); return code }
	tok := alice.token()
	if c := ok(tok); c != http.StatusNotFound {
		t.Fatalf("a good token: %d", c)
	}
	// Changed signature, issuer of our own making, another key.
	parts := strings.Split(tok, ".")
	sig := []byte(parts[2])
	sig[5] ^= 1
	if c := ok(parts[0] + "." + parts[1] + "." + string(sig)); c != http.StatusUnauthorized {
		t.Errorf("changed signature: %d", c)
	}
	other, _ := newSessionTokens(e.http.URL, e.srv.sessions, e.srv.now)
	sess, _ := e.srv.sessions.bySid(sidOf(t, tok))
	forged, _, _ := other.mint(sess)
	if c := ok(forged); c != http.StatusUnauthorized {
		t.Errorf("another key: %d", c)
	}
	// Expired.
	now = now.Add(tokenLifetime + tokenLeeway + time.Second)
	if c := ok(tok); c != http.StatusUnauthorized {
		t.Errorf("expired: %d", c)
	}
	// Ended by logout.
	tok = alice.token()
	if c := ok(tok); c != http.StatusNotFound {
		t.Fatalf("a fresh token: %d", c)
	}
	if code, _ := alice.post("/logout", nil, alice.csrf()); code != http.StatusNoContent {
		t.Fatalf("logout: %d", code)
	}
	if c := ok(tok); c != http.StatusUnauthorized {
		t.Errorf("after logout: %d", c)
	}
	// Ended by a restart: the key is new.
	bob := e.browser()
	bob.login("bob-sub", "")
	tok = bob.token()
	e.restart()
	e.mountAPI()
	if c := ok(tok); c != http.StatusUnauthorized {
		t.Errorf("after a restart: %d", c)
	}
	if c := ok(bob.token()); c != http.StatusNotFound {
		t.Errorf("a token minted after the restart: %d", c)
	}
	// A token from the login provider's issuer is not a session token.
	idTok, _ := e.iss.Mint(tokenissuer.Token{Subject: "bob-sub", Audience: []string{e.http.URL}, Issuer: e.http.URL + "/web-session"})
	if c := ok(idTok); c != http.StatusUnauthorized {
		t.Errorf("another issuer's token claiming ours: %d", c)
	}
}

func TestSessionTokenMintLimit(t *testing.T) {
	e := newAPIEnv(t)
	alice := e.browser()
	alice.login("alice-sub", "")
	for i := range tokenMintRate.Burst {
		if code, _ := alice.post("/web/api/token", nil, alice.csrf()); code != http.StatusOK {
			t.Fatalf("mint %d: %d", i, code)
		}
	}
	if code, _ := alice.post("/web/api/token", nil, alice.csrf()); code != http.StatusTooManyRequests {
		t.Errorf("over the limit: %d", code)
	}
	other := e.browser()
	other.login("alice-sub", "")
	if code, _ := other.post("/web/api/token", nil, other.csrf()); code != http.StatusOK {
		t.Errorf("another session of alice's: %d", code)
	}
}

// TestSessionTokenIsTheUsersOwn: bob's token reads and cancels only bob's.
func TestSessionTokenIsTheUsersOwn(t *testing.T) {
	e := newAPIEnv(t)
	alice, bob := e.browser(), e.browser()
	alice.login("alice-sub", "")
	bob.login("bob-sub", "")
	sleep := map[string]any{"name": "s", "executable": "/bin/sleep", "arguments": []string{"300"}}
	_, job := e.api("POST", "/api/v2/compute/job/"+e.res, alice.token(), sleep, nil)
	id := job["id"].(string)
	btok := bob.token()
	if code, _ := e.api("GET", "/api/v2/compute/status/"+e.res+"/"+id, btok, nil, nil); code != http.StatusNotFound {
		t.Errorf("bob reads alice's job: %d", code)
	}
	if code, _ := e.api("DELETE", "/api/v2/compute/cancel/"+e.res+"/"+id, btok, nil, nil); code != http.StatusNotFound {
		t.Errorf("bob cancels alice's job: %d", code)
	}
	if e.compute.Jobs()[0].Canceled {
		t.Fatal("canceled by bob")
	}
	if code, _ := e.api("DELETE", "/api/v2/compute/cancel/"+e.res+"/"+id, alice.token(), nil, nil); code/100 != 2 {
		t.Errorf("alice cancels her job: %d", code)
	}
}

func TestTestJobHeader(t *testing.T) {
	e := newAPIEnv(t)
	alice, bob := e.browser(), e.browser()
	alice.login("alice-sub", "")
	bob.login("bob-sub", "")
	launch := "/api/v2/compute/job/" + e.res
	test := http.Header{iri.TestJobHeader: {"1"}}
	if code, out := e.api("POST", launch, alice.token(), hello, test); code != http.StatusOK {
		t.Fatalf("test job: %d %v", code, out)
	}
	if j := e.compute.Jobs()[0]; !j.Test || j.Owner != "alice" {
		t.Errorf("job %+v: want alice's test job", j)
	}
	// On a token of the login provider's issuer, the header is ignored.
	tok, _ := e.iss.Mint(tokenissuer.Token{Subject: "alice-sub", Audience: []string{"https://iri.test"}})
	if code, _ := e.api("POST", launch, tok, hello, test); code != http.StatusOK {
		t.Fatal("client launch")
	}
	if j := e.compute.Jobs()[1]; j.Test {
		t.Error("a client's job was marked a test job")
	}
	// 5 test jobs at once, then 429; plain jobs and bob's still go.
	atok := alice.token()
	for i := 1; i < iri.TestJobBurst; i++ {
		if code, _ := e.api("POST", launch, atok, hello, test); code != http.StatusOK {
			t.Fatalf("test job %d: %d", i, code)
		}
	}
	code, out := e.api("POST", launch, atok, hello, test)
	if code != http.StatusTooManyRequests || !strings.Contains(out["detail"].(string), "test jobs") {
		t.Errorf("over the test-job limit: %d %v", code, out)
	}
	if code, _ := e.api("POST", launch, atok, hello, nil); code != http.StatusOK {
		t.Errorf("a plain job over the test-job limit: %d", code)
	}
	if code, _ := e.api("POST", launch, bob.token(), hello, test); code != http.StatusOK {
		t.Errorf("bob's test job: %d", code)
	}
}

// sidOf is a token's sid.
func sidOf(t *testing.T, tok string) string {
	t.Helper()
	parsed, err := jwt.ParseSigned(tok, []jose.SignatureAlgorithm{jose.ES256})
	if err != nil {
		t.Fatal(err)
	}
	var c tokenClaims
	_ = parsed.UnsafeClaimsWithoutVerification(&c)
	return c.SID
}

// TestInProcessTokenOnlyInProcess: the bearer token of an in-process call
// authenticates nothing when it arrives without its context.
func TestInProcessTokenOnlyInProcess(t *testing.T) {
	e := newAPIEnv(t)
	p := principal.Principal{LocalUser: "alice", Provider: "stub"}
	path := e.http.URL + "/api/v2/compute/status/" + e.res + "/1.0"
	in, err := iri.NewInProcessRequest(t.Context(), "GET", path, nil, p)
	if err != nil {
		t.Fatal(err)
	}
	// In process: authenticated (alice has no such job: 404, not 401).
	rec := &recorder{header: http.Header{}}
	(*e.srv.api.Load()).ServeHTTP(rec, in)
	if rec.status != http.StatusNotFound {
		t.Errorf("in-process call: %d %s", rec.status, rec.body.String())
	}
	// The same token over the network: 401.
	req, _ := http.NewRequest("GET", path, nil)
	req.Header.Set("Authorization", in.Header.Get("Authorization"))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("the in-process token over the network: %s", resp.Status)
	}
	// Another token with the context: 401.
	in2, _ := iri.NewInProcessRequest(t.Context(), "GET", path, nil, p)
	in2.Header.Set("Authorization", "Bearer guess")
	rec = &recorder{header: http.Header{}}
	(*e.srv.api.Load()).ServeHTTP(rec, in2)
	if rec.status != http.StatusUnauthorized {
		t.Errorf("a wrong token with the context: %d", rec.status)
	}
}

func TestTestJobMarkInActivity(t *testing.T) {
	e := newEnv(t)
	e.mirror.ads[tableJobs] = append(e.mirror.ads[tableJobs], jobAd("alice", 110, 1, 0, "iri-test-hello")+"\nIriTestJob = true")
	b := e.browser()
	b.login("alice-sub", "")
	var got activityResponse
	b.getJSON("/web/api/activity", &got)
	marked := map[string]bool{}
	for _, r := range got.Rows {
		marked[r.ID] = r.Test
	}
	if !marked["110.0"] || marked["101.0"] {
		t.Errorf("test marks %v", marked)
	}
}
