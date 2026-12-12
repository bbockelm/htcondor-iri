package webui

import (
	"io"
	"maps"
	"net/http"
	"strings"
	"testing"
)

func TestResolve(t *testing.T) {
	for p, want := range map[string]string{
		"":                                     "index.html",
		"activity":                             "activity.html",
		"docs":                                 "docs.html",
		"docs/using/overview":                  "docs/_/_.html",
		"docs/operating/web-interface":         "docs/_/_.html",
		"docs/using/overview.txt":              "docs/_/_.txt",
		"docs/using/overview/__next._tree.txt": "docs/_/_/__next._tree.txt",
		"_next/static/chunks/app.js":           "_next/static/chunks/app.js",
		"docs/x":                               "",
		"docs/a/b/c":                           "",
		"nope":                                 "",
		"../etc/passwd":                        "",
		"docs/../index.html":                   "",
		"docs//x":                              "",
		"docs/x/y/__next.other.txt":            "",
	} {
		if got := resolve(testPages, p); got != want {
			t.Errorf("resolve(%q) = %q, want %q", p, got, want)
		}
	}
	// Dotted parameters name a page.
	act := maps.Clone(testPages)
	act["activity/_/_.html"] = act["index.html"]
	for _, p := range []string{"activity/job/151.0", "activity/task/152.0-00000000000000000000000000125de8"} {
		if got := resolve(act, p); got != "activity/_/_.html" {
			t.Errorf("resolve(%q) = %q", p, got)
		}
	}
}

func TestPagesAndHeaders(t *testing.T) {
	e := newEnv(t)
	b := e.browser()
	get := func(p string) (*http.Response, string) {
		resp := b.do("GET", p, nil)
		body, _ := io.ReadAll(resp.Body)
		return resp, string(body)
	}
	for p, want := range map[string]string{
		"/":                           "home",
		"/docs/using/overview":        "doc page",
		"/docs/using/overview.txt":    "doc rsc",
		"/activity":                   "activity",
		"/_next/static/chunks/app.js": "console.log",
	} {
		resp, body := get(p)
		if resp.StatusCode != http.StatusOK || !strings.Contains(body, want) {
			t.Errorf("GET %s: %s %q", p, resp.Status, body)
		}
	}
	resp, body := get("/no/such/page")
	if resp.StatusCode != http.StatusNotFound || !strings.Contains(body, "not found") {
		t.Errorf("unknown page: %s %q", resp.Status, body)
	}
	if resp, _ := get("/web/api/nothing"); resp.StatusCode != http.StatusNotFound || !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		t.Errorf("unknown web API route: %s %s", resp.Status, resp.Header.Get("Content-Type"))
	}
	if resp := b.do("POST", "/activity", nil); resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST to a page: %s", resp.Status)
	}
	resp, _ = get("/_next/static/chunks/app.js")
	if !strings.Contains(resp.Header.Get("Cache-Control"), "immutable") {
		t.Errorf("static chunk Cache-Control %q", resp.Header.Get("Cache-Control"))
	}

	// The headers on pages, web API answers, errors and redirects.
	for _, p := range []string{"/", "/docs/using/overview", "/web/api/session", "/web/api/activity", "/no/such/page", "/login"} {
		resp := b.do("GET", p, nil)
		csp := resp.Header.Get("Content-Security-Policy")
		if !strings.Contains(csp, "connect-src 'self'") || !strings.Contains(csp, "default-src 'self'") ||
			!strings.Contains(csp, "frame-ancestors 'none'") || !strings.Contains(csp, "object-src 'none'") ||
			strings.Contains(csp, "unsafe-eval") {
			t.Errorf("%s: CSP %q", p, csp)
		}
		if resp.Header.Get("X-Content-Type-Options") != "nosniff" || resp.Header.Get("X-Frame-Options") != "DENY" {
			t.Errorf("%s: headers %v", p, resp.Header)
		}
	}
	if resp := b.do("GET", "/web/api/session", nil); resp.Header.Get("Cache-Control") != "no-store" {
		t.Errorf("web API Cache-Control %q", resp.Header.Get("Cache-Control"))
	}
}

func TestWithoutPages(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Pages = nil })
	if DistFS() != nil {
		t.Skip("built with embed_web")
	}
	resp := e.browser().do("GET", "/", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("no pages: %s", resp.Status)
	}
	if resp := e.browser().do("GET", "/web/api/session", nil); resp.StatusCode != http.StatusOK {
		t.Errorf("web API without pages: %s", resp.Status)
	}
}
