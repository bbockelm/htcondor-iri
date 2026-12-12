package webui

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/fstest"

	"github.com/bbockelm/htcondor-iri/internal/config"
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

// pageView is an export and the requests one view of /docs makes in a
// browser, as measured for /activity: script chunks, styles, a font, the
// API reference's Swagger files, Next.js prefetches of the other pages
// (RSC header and _rsc query), and the web API's info and session calls.
type pageView struct {
	fsys     fstest.MapFS
	requests []viewRequest
}

type viewRequest struct {
	path string
	rsc  bool
}

func newPageView() pageView {
	v := pageView{fsys: fstest.MapFS{
		"index.html":                    {Data: []byte("<html>home</html>")},
		"docs.html":                     {Data: []byte("<html>docs</html>")},
		"activity.html":                 {Data: []byte("<html>activity</html>")},
		"api-reference.html":            {Data: []byte("<html>api</html>")},
		"docs.txt":                      {Data: []byte("rsc")},
		"404.html":                      {Data: []byte("<html>not found</html>")},
		"favicon.ico":                   {Data: []byte("ico")},
		"swagger/swagger-ui-bundle.js":  {Data: []byte("swagger")},
		"swagger/swagger-ui.css":        {Data: []byte("css")},
		"_next/static/css/app.css":      {Data: []byte("css")},
		"_next/static/media/font.woff2": {Data: []byte("font")},
	}}
	add := func(p string, rsc bool) { v.requests = append(v.requests, viewRequest{p, rsc}) }
	add("/docs", false)
	for _, p := range []string{"/docs.txt?_rsc=abc", "/favicon.ico", "/swagger/swagger-ui-bundle.js", "/swagger/swagger-ui.css",
		"/_next/static/css/app.css", "/_next/static/media/font.woff2"} {
		add(p, false)
	}
	for i := range 24 {
		name := fmt.Sprintf("_next/static/chunks/c%02d.js", i)
		v.fsys[name] = &fstest.MapFile{Data: []byte("chunk")}
		add("/"+name, false)
	}
	pages := []string{"/", "/activity", "/api-reference", "/docs"}
	for i := range 15 {
		add(fmt.Sprintf("%s?_rsc=%d", pages[i%len(pages)], i), true)
	}
	add("/web/api/info", false)
	add("/web/api/session", false)
	add("/web/api/docs", false)
	return v
}

// TestPageViewCostsAboutOneToken: under the default limits, a page view
// with everything it fetches repeats many times from one address without
// a 429; each view costs the address two tokens, for the page itself and
// the anonymous session check.
func TestPageViewCostsAboutOneToken(t *testing.T) {
	view := newPageView()
	rate := func(r config.Rate) ratelimit.Rate { return ratelimit.Rate{PerSecond: r.PerSecond, Burst: r.Burst} }
	for _, tc := range []struct {
		name   string
		client ratelimit.Rate
		views  int
	}{
		// The defaults: thirty views are 1,500 requests, far past the
		// client burst of 200 had everything counted.
		{"defaults", rate(config.DefaultClient), 30},
		// A burst of 4 and no refill: two views, two tokens each.
		{"two tokens a view", ratelimit.Rate{PerSecond: 0.001, Burst: 4}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, func(o *Options) { o.Pages = view.fsys })
			in := ratelimit.NewIncoming(ratelimit.IncomingConfig{
				Global: rate(config.DefaultGlobal), InFlight: config.DefaultInFlight,
				Client: tc.client, Login: rate(config.DefaultLogin), AuthFailure: rate(config.DefaultAuthFailure),
			})
			e.http.Config.Handler = iri.Throttle(e.http.Config.Handler, in, iri.ThrottleOptions{
				Unmetered: StaticFile, SessionCookie: SessionCookie, SessionPrefix: SessionPrefix,
			})
			b := e.browser()
			sent := 0
			for n := range tc.views {
				for _, q := range view.requests {
					var hdr http.Header
					if q.rsc {
						hdr = http.Header{"Rsc": {"1"}, "Next-Router-Prefetch": {"1"}}
					}
					resp := b.do("GET", q.path, hdr)
					sent++
					if resp.StatusCode != http.StatusOK {
						t.Fatalf("view %d, %s: %d", n+1, q.path, resp.StatusCode)
					}
				}
			}
			if want := tc.views * len(view.requests); sent != want || len(view.requests) < 49 {
				t.Fatalf("sent %d requests (%d a view), want %d", sent, len(view.requests), want)
			}
			if n := in.Stats().TotalRefused(); n != 0 {
				t.Fatalf("%d requests refused", n)
			}
			if tc.client.Burst == 4 {
				// The two views spent the burst: the next page is refused,
				// what it would fetch is not.
				if c := b.do("GET", "/docs", nil).StatusCode; c != http.StatusTooManyRequests {
					t.Fatalf("third page: %d, want 429", c)
				}
				for _, q := range view.requests[1:] {
					if q.path == "/web/api/session" {
						continue
					}
					if c := b.do("GET", q.path, http.Header{"Rsc": {"1"}}).StatusCode; c != http.StatusOK {
						t.Fatalf("%s after the page limit: %d", q.path, c)
					}
				}
			}
		})
	}
}

func TestStaticFile(t *testing.T) {
	for _, tc := range []struct {
		method, path string
		want         bool
	}{
		{"GET", "/_next/static/chunks/app.js", true},
		{"HEAD", "/_next/static/css/a.css", true},
		{"GET", "/swagger/swagger-ui-bundle.js", true},
		{"GET", "/favicon.ico", true},
		{"GET", "/docs/using/jobs.txt", true},
		{"GET", "/", false},
		{"GET", "/activity", false},
		{"GET", "/docs.html", false},
		{"GET", "/web/api/activity", false},
		{"GET", "/web/api/x.js", false},
		{"GET", "/api/v2/facility", false},
		{"GET", "/api/x.js", false},
		{"GET", "/openapi.json", false},
		{"GET", "/metrics", false},
		{"GET", "/login", false},
		{"GET", "/login/callback", false},
		{"POST", "/_next/static/chunks/app.js", false},
		{"GET", "/activity?_rsc=1x2y", true},
		{"GET", "/web/api/info", true},
		{"GET", "/web/api/docs", true},
		{"GET", "/web/api/docs/using/jobs", true},
		{"GET", "/web/api/session", false},
		{"GET", "/web/api/docsx", false},
	} {
		r := httptest.NewRequest(tc.method, tc.path, nil)
		if got := StaticFile(r); got != tc.want {
			t.Errorf("%s %s: %v, want %v", tc.method, tc.path, got, tc.want)
		}
	}
	for _, h := range [][2]string{{"RSC", "1"}, {"Next-Router-Prefetch", "1"}} {
		r := httptest.NewRequest("GET", "/activity", nil)
		r.Header.Set(h[0], h[1])
		if !StaticFile(r) {
			t.Errorf("a page request with %s: %s is metered", h[0], h[1])
		}
	}
}
