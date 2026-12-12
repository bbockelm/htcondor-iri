package webui

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/PelicanPlatform/classad/classad"

	"github.com/bbockelm/htcondor-iri/auth/oidc"
	"github.com/bbockelm/htcondor-iri/docs"
	"github.com/bbockelm/htcondor-iri/test/tokenissuer"
)

const (
	testClientID = "iri-web"
	testSecret   = "web-secret"
)

// fakeMirror answers every query with all of its ads for the table,
// whatever the constraint: the activity reads must keep other users' ads
// out by themselves. It records the constraints it was given.
type fakeMirror struct {
	mu    sync.Mutex
	ads   map[string][]string
	cons  []string
	fails bool
}

func (m *fakeMirror) Query(_ context.Context, table, constraint string, _ []string, _ int) ([]*classad.ClassAd, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cons = append(m.cons, constraint)
	if m.fails {
		return nil, io.ErrUnexpectedEOF
	}
	var out []*classad.ClassAd
	for _, text := range m.ads[table] {
		ad, err := classad.ParseOld(text)
		if err != nil {
			return nil, err
		}
		out = append(out, ad)
	}
	return out, nil
}

func (m *fakeMirror) constraints() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.cons...)
}

func b64(v any) string {
	b, _ := json.Marshal(v)
	return base64.StdEncoding.EncodeToString(b)
}

// jobAd is an IRI job ad in old ClassAd syntax.
func jobAd(owner string, cluster, status, exit int, name string) string {
	return strings.Join([]string{
		"ClusterId = " + itoa(cluster), "ProcId = 0", `Owner = "` + owner + `"`, "IriJob = true",
		"JobStatus = " + itoa(status), "ExitCode = " + itoa(exit), "QDate = " + itoa(1700000000+cluster),
		`JobBatchName = "` + name + `"`, `IriResource = "res-compute"`, "EnteredCurrentStatus = 1700000100",
	}, "\n")
}

// taskAd is an IRI task ad whose result is in the ad.
func taskAd(owner string, cluster, status, exit int, op, path, output string) string {
	lines := []string{
		"ClusterId = " + itoa(cluster), "ProcId = 0", `Owner = "` + owner + `"`, "IriTask = true",
		`IriTaskOp = "` + op + `"`, `IriTaskNonce = "0123456789abcdef0123456789abcdef"`,
		`IriTaskArgs = "` + b64(map[string]any{"path": path}) + `"`,
		"JobStatus = " + itoa(status), "ExitCode = " + itoa(exit), "QDate = " + itoa(1700000000+cluster),
		`IriResource = "res-home"`, "EnteredCurrentStatus = 1700000100",
	}
	if output != "" {
		lines = append(lines, `IriTaskResult = "`+b64(map[string]any{"output": output})+`"`)
	}
	return strings.Join(lines, "\n")
}

var itoa = strconv.Itoa

// testPages is a stand-in static export.
var testPages = fstest.MapFS{
	"index.html":                 {Data: []byte("<html>home</html>")},
	"activity.html":              {Data: []byte("<html>activity</html>")},
	"404.html":                   {Data: []byte("<html>not found</html>")},
	"docs.html":                  {Data: []byte("<html>docs index</html>")},
	"docs/_/_.html":              {Data: []byte("<html>doc page</html>")},
	"docs/_/_.txt":               {Data: []byte("doc rsc")},
	"docs/_/_/__next._tree.txt":  {Data: []byte("doc tree")},
	"_next/static/chunks/app.js": {Data: []byte("console.log(1)")},
}

// env is a web interface wired to a stub OIDC issuer.
type env struct {
	t      *testing.T
	iss    *tokenissuer.Server
	srv    *Server
	http   *httptest.Server
	mirror *fakeMirror
	// mapfile is the login provider's mapfile.
	mapfile string
}

func newEnv(t *testing.T, mod ...func(*Options)) *env {
	t.Helper()
	iss := tokenissuer.Start(t, tokenissuer.Options{}, false)
	iss.SetClientSecret(testClientID, testSecret)
	dir := t.TempDir()
	mapfile := filepath.Join(dir, "users.map")
	lines := "SCITOKENS \"" + iss.URL() + ",alice-sub\" alice\n" +
		"SCITOKENS \"" + iss.URL() + ",bob-sub\" bob\n" +
		"SCITOKENS \"" + iss.URL() + ",ops-sub\" ops\n"
	if err := os.WriteFile(mapfile, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	prov, err := oidc.New(oidc.Config{
		Name: "stub", Issuer: iss.URL(), Audiences: []string{"https://iri.test"},
		Mapfile: mapfile, HTTPClient: iss.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, iss: iss, mapfile: mapfile, mirror: &fakeMirror{ads: map[string][]string{
		tableJobs: {
			jobAd("alice", 101, 2, 0, "alice-running"),
			jobAd("bob", 102, 1, 0, "bob-queued"),
			taskAd("alice", 103, 2, 0, "ls", "/home/alice", ""),
			jobAd("Alice", 104, 1, 0, "case-folded-owner"),
		},
		tableHistory: {
			jobAd("alice", 90, 4, 3, "alice-failed"),
			jobAd("bob", 91, 4, 0, "bob-done"),
			taskAd("alice", 92, 4, 0, "view", "/home/alice/secret.txt", "alice's file content"),
			taskAd("bob", 93, 4, 0, "view", "/home/bob/notes.txt", "bob's file content"),
			taskAd("bob", 94, 4, 1, "rm", "/home/bob/x", "Error: permission denied"),
		},
	}}}
	// The public URL must be known before the server is: start the
	// listener first.
	e.http = httptest.NewUnstartedServer(nil)
	e.http.Start()
	t.Cleanup(e.http.Close)
	o := Options{
		PublicURL: e.http.URL,
		Facility:  "Test Facility",
		Login: Login{
			Provider: prov, ProviderName: "stub", ClientID: testClientID, ClientSecret: testSecret,
			Scopes: []string{"openid"}, RedirectURL: e.http.URL + "/login/callback",
		},
		Admins:      []string{"ops"},
		SessionFile: filepath.Join(dir, "state", "web-sessions.json"),
		Mirror:      e.mirror,
		Resources:   []Resource{{ID: "res-compute", Name: "pool", Kind: "compute"}, {ID: "res-home", Name: "home", Kind: "filesystem"}},
		Pages:       testPages,
		Docs:        &Docs{FS: testDocs, Values: testValues},
		Logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:         func() time.Time { return time.Unix(1700001000, 0) },
	}
	for _, m := range mod {
		m(&o)
	}
	srv, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	e.srv = srv
	t.Cleanup(srv.Close)
	e.http.Config.Handler = srv.Mount(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	}))
	return e
}

// browser holds cookies the way a browser does for one host (Secure
// cookies included: the test server is plain HTTP on loopback).
type browser struct {
	t       *testing.T
	e       *env
	cookies map[string]*http.Cookie
}

func (e *env) browser() *browser {
	return &browser{t: e.t, e: e, cookies: map[string]*http.Cookie{}}
}

var noRedirect = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// do sends a request to the web server with the browser's cookies and
// keeps the cookies it sets.
func (b *browser) do(method, path string, hdr http.Header) *http.Response {
	b.t.Helper()
	req, err := http.NewRequest(method, b.e.http.URL+path, nil)
	if err != nil {
		b.t.Fatal(err)
	}
	for k, vs := range hdr {
		req.Header[k] = vs
	}
	for _, c := range b.cookies {
		req.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
	}
	resp, err := noRedirect.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	b.t.Cleanup(func() { _ = resp.Body.Close() })
	for _, c := range resp.Cookies() {
		if c.MaxAge < 0 {
			delete(b.cookies, c.Name)
		} else {
			b.cookies[c.Name] = c
		}
	}
	return resp
}

// authorize plays the user at the issuer's sign-in page: it posts the
// authorization request back with the subject and decision, and returns
// the redirect to the server's callback.
func (b *browser) authorize(authzURL, subject, decision string) string {
	b.t.Helper()
	u, err := url.Parse(authzURL)
	if err != nil {
		b.t.Fatal(err)
	}
	form := u.Query()
	form.Set("subject", subject)
	form.Set("decision", decision)
	resp, err := noRedirect.PostForm(b.e.iss.URL()+tokenissuer.AuthorizePath, form)
	if err != nil {
		b.t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		b.t.Fatalf("authorize: %s", resp.Status)
	}
	return resp.Header.Get("Location")
}

// login runs the whole flow for subject and returns where the callback
// sent the browser.
func (b *browser) login(subject, next string) string {
	b.t.Helper()
	resp := b.do("GET", "/login?next="+url.QueryEscape(next), nil)
	if resp.StatusCode != http.StatusFound {
		b.t.Fatalf("/login: %s", resp.Status)
	}
	cb := b.authorize(resp.Header.Get("Location"), subject, "allow")
	return b.callback(cb)
}

// callback follows the issuer's redirect to the server.
func (b *browser) callback(location string) string {
	b.t.Helper()
	u, err := url.Parse(location)
	if err != nil {
		b.t.Fatal(err)
	}
	resp := b.do("GET", u.RequestURI(), nil)
	if resp.StatusCode != http.StatusFound {
		b.t.Fatalf("callback: %s", resp.Status)
	}
	return resp.Header.Get("Location")
}

// getJSON fetches path and decodes the JSON answer.
func (b *browser) getJSON(path string, out any) int {
	b.t.Helper()
	resp := b.do("GET", path, nil)
	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			b.t.Fatalf("%s: %v", path, err)
		}
	}
	return resp.StatusCode
}

var testDocs = fstest.MapFS{
	"README.md":              {Data: []byte("# Index\n\n- [Using](using/a-page.md) Example Facility\n")},
	"using/a-page.md":        {Data: []byte("# Using Example Facility\n\nCall https://iri.example.org/api/v2 or the issuer https://iri.example.org/issuer on ap.example.org.\n")},
	"using/b-page.md":        {Data: []byte("No heading here.\n")},
	"using/notes.txt":        {Data: []byte("not markdown")},
	"operating/install.md":   {Data: []byte("# Install\n")},
	"design_notes/DESIGN.md": {Data: []byte("# Design\n")},
	"private/secret.md":      {Data: []byte("# Not a section\n")},
}

var testValues = map[docs.Key]string{
	docs.KeyPublicURL:    "https://iri.chtc.wisc.edu/",
	docs.KeyIssuerURL:    "https://iri.chtc.wisc.edu/issuer-x",
	docs.KeyScheddHost:   "ap2001.chtc.wisc.edu",
	docs.KeyFacilityName: "CHTC",
}
