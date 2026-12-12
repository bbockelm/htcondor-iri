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

// assetPages is an export with one page and the files a load of it
// fetches: forty script chunks, styles, a font, its payload and the API
// reference's Swagger files.
func assetPages() (fstest.MapFS, []string) {
	fsys := fstest.MapFS{
		"index.html":                    {Data: []byte("<html>home</html>")},
		"docs.html":                     {Data: []byte("<html>docs</html>")},
		"docs.txt":                      {Data: []byte("rsc")},
		"404.html":                      {Data: []byte("<html>not found</html>")},
		"favicon.ico":                   {Data: []byte("ico")},
		"swagger/swagger-ui-bundle.js":  {Data: []byte("swagger")},
		"swagger/swagger-ui.css":        {Data: []byte("css")},
		"_next/static/css/app.css":      {Data: []byte("css")},
		"_next/static/media/font.woff2": {Data: []byte("font")},
	}
	assets := []string{"/docs.txt?_rsc=abc", "/favicon.ico", "/swagger/swagger-ui-bundle.js", "/swagger/swagger-ui.css",
		"/_next/static/css/app.css", "/_next/static/media/font.woff2"}
	for i := range 40 {
		name := fmt.Sprintf("_next/static/chunks/c%02d.js", i)
		fsys[name] = &fstest.MapFile{Data: []byte("chunk")}
		assets = append(assets, "/"+name)
	}
	return fsys, assets
}

// TestStaticFilesAreUnmetered: under the default limits, a page with its
// whole asset set loads many times from one address without a 429; each
// load costs its client one token, for the page itself.
func TestStaticFilesAreUnmetered(t *testing.T) {
	pages, assets := assetPages()
	rate := func(r config.Rate) ratelimit.Rate { return ratelimit.Rate{PerSecond: r.PerSecond, Burst: r.Burst} }
	for _, tc := range []struct {
		name   string
		client ratelimit.Rate
		loads  int
	}{
		// The defaults: twenty loads are 920 requests, far past the
		// client burst of 200 had the assets counted.
		{"defaults", rate(config.DefaultClient), 20},
		// A burst of 3 and no refill: three loads, one token each.
		{"one token a load", ratelimit.Rate{PerSecond: 0.001, Burst: 3}, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, func(o *Options) { o.Pages = pages })
			in := ratelimit.NewIncoming(ratelimit.IncomingConfig{
				Global: rate(config.DefaultGlobal), InFlight: config.DefaultInFlight,
				Client: tc.client, Login: rate(config.DefaultLogin), AuthFailure: rate(config.DefaultAuthFailure),
			})
			e.http.Config.Handler = iri.Throttle(e.http.Config.Handler, in, iri.ThrottleOptions{
				Unmetered: StaticFile, SessionCookie: SessionCookie, SessionPrefix: SessionPrefix,
			})
			b := e.browser()
			requests := 0
			for load := range tc.loads {
				for _, p := range append([]string{"/docs"}, assets...) {
					resp := b.do("GET", p, nil)
					requests++
					if resp.StatusCode != http.StatusOK {
						t.Fatalf("load %d, %s: %d", load+1, p, resp.StatusCode)
					}
				}
			}
			if want := tc.loads * (1 + len(assets)); requests != want || len(assets) < 46 {
				t.Fatalf("made %d requests (%d assets), want %d", requests, len(assets), want)
			}
			if n := in.Stats().TotalRefused(); n != 0 {
				t.Fatalf("%d requests refused", n)
			}
			if tc.client.Burst == 3 {
				// The three page loads spent the burst; the next page
				// is refused, its assets are not.
				if c := b.do("GET", "/docs", nil).StatusCode; c != http.StatusTooManyRequests {
					t.Fatalf("fourth page: %d, want 429", c)
				}
				if c := b.do("GET", assets[6], nil).StatusCode; c != http.StatusOK {
					t.Fatalf("asset after the page limit: %d", c)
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
		{"GET", "/login", false},
		{"GET", "/login/callback", false},
		{"POST", "/_next/static/chunks/app.js", false},
	} {
		r := httptest.NewRequest(tc.method, tc.path, nil)
		if got := StaticFile(r); got != tc.want {
			t.Errorf("%s %s: %v, want %v", tc.method, tc.path, got, tc.want)
		}
	}
}
