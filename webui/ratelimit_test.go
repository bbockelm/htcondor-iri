package webui

import (
	"net/http"
	"testing"

	"github.com/bbockelm/htcondor-iri/internal/ratelimit"
	"github.com/bbockelm/htcondor-iri/iri"
)

// TestSessionsThrottledByAccount: behind the rate limits, two users
// logged in from one address each have a bucket of their own, apart
// from the address's bucket for anonymous requests.
func TestSessionsThrottledByAccount(t *testing.T) {
	e := newEnv(t)
	alice, bob := e.browser(), e.browser()
	alice.login("alice-sub", "/activity")
	bob.login("bob-sub", "/activity")

	// From here on every request goes through the limits. The rate is
	// low enough that nothing refills during the test.
	e.http.Config.Handler = iri.Throttle(e.http.Config.Handler, ratelimit.NewIncoming(ratelimit.IncomingConfig{
		Client: ratelimit.Rate{PerSecond: 0.001, Burst: 3},
	}), iri.ThrottleOptions{SessionCookie: SessionCookie, SessionPrefix: SessionPrefix})

	get := func(b *browser, path string) int {
		t.Helper()
		return b.do("GET", path, nil).StatusCode
	}
	for i := range 3 {
		if c := get(alice, "/web/api/activity"); c != http.StatusOK {
			t.Fatalf("alice's request %d: %d", i+1, c)
		}
	}
	resp := alice.do("GET", "/web/api/activity", nil)
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("alice's fourth request: %d, Retry-After %q; want 429 with Retry-After", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	for i := range 3 {
		if c := get(bob, "/web/api/activity"); c != http.StatusOK {
			t.Fatalf("bob's request %d, from alice's address, throttled by her: %d", i+1, c)
		}
	}
	if c := get(bob, "/web/api/activity"); c != http.StatusTooManyRequests {
		t.Fatalf("bob's fourth request: %d, want 429", c)
	}
	// Anonymous requests from the same address have the address's own
	// bucket, untouched by either user.
	anon := e.browser()
	for i := range 3 {
		if c := get(anon, "/web/api/info"); c != http.StatusOK {
			t.Fatalf("anonymous request %d: %d", i+1, c)
		}
	}
	if c := get(anon, "/web/api/info"); c != http.StatusTooManyRequests {
		t.Fatalf("fourth anonymous request: %d, want 429", c)
	}
	// A cookie that names no session is the address's: its bucket is spent.
	stale := e.browser()
	stale.cookies[SessionCookie] = &http.Cookie{Name: SessionCookie, Value: "no-such-session"}
	if c := get(stale, "/web/api/activity"); c != http.StatusUnauthorized {
		t.Fatalf("stale cookie: %d, want 401 (charged to the address afterwards)", c)
	}
}
