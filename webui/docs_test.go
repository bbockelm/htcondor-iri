package webui

import (
	"io/fs"
	"net/http"
	"strings"
	"testing"

	"github.com/bbockelm/htcondor-iri/docs"
	"github.com/bbockelm/htcondor-iri/internal/config"
)

type docAnswer struct {
	Section  string `json:"section"`
	Slug     string `json:"slug"`
	Title    string `json:"title"`
	Markdown string `json:"markdown"`
}

func TestDocs(t *testing.T) {
	e := newEnv(t)
	b := e.browser() // logged out: the docs are public
	var d docAnswer
	if code := b.getJSON("/web/api/docs", &d); code != http.StatusOK || d.Title != "Index" || !strings.Contains(d.Markdown, "CHTC") {
		t.Fatalf("index: %d %+v", code, d)
	}
	if code := b.getJSON("/web/api/docs/using/a-page", &d); code != http.StatusOK {
		t.Fatalf("page: %d", code)
	}
	want := "# Using CHTC\n\nCall https://iri.chtc.wisc.edu/api/v2 or the issuer https://iri.chtc.wisc.edu/issuer-x on ap2001.chtc.wisc.edu.\n"
	if d.Markdown != want || d.Title != "Using CHTC" || d.Section != "using" || d.Slug != "a-page" {
		t.Errorf("page: %+v\nwant markdown %q", d, want)
	}
	if code := b.getJSON("/web/api/docs/using/b-page", &d); code != http.StatusOK || d.Title != "b-page" {
		t.Errorf("page without a heading: %d %+v", code, d)
	}
	for _, p := range []string{
		"/web/api/docs/private/secret",      // not a section
		"/web/api/docs/design_notes/DESIGN", // not a section, though in FS
		"/web/api/docs/using/notes.txt",
		"/web/api/docs/using/notes",
		"/web/api/docs/using/..%2Fprivate%2Fsecret",
		"/web/api/docs/using/.hidden",
		"/web/api/docs/using/missing",
		"/web/api/docs/README/x",
	} {
		if code := b.getJSON(p, nil); code != http.StatusNotFound {
			t.Errorf("%s: %d", p, code)
		}
	}
}

// TestDocsValues: every term of the documentation's vocabulary has a
// deployment value, and the issuer URL only where there is an issuer.
func TestDocsValues(t *testing.T) {
	params := func(kv ...string) map[string]string {
		m := map[string]string{
			"IRI_FACILITY_NAME":       "CHTC",
			"IRI_FACILITY_SHORT_NAME": "chtc",
			"IRI_PUBLIC_URL":          "https://iri.chtc.wisc.edu/",
			"IRI_SCHEDD_NAME":         "iri@ap2001.chtc.wisc.edu",
		}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	load := func(m map[string]string) *config.Config {
		t.Helper()
		c, err := config.FromParams(mapParams(m))
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	remote := load(params("IRI_TOPOLOGY", "REMOTE", "IRI_SCHEDD_ADDRESS", "<10.0.0.1:9618>"))
	v := DocsValues(remote)
	for _, term := range docs.Vocabulary {
		if v[term.Key] == "" {
			t.Errorf("no value for %s (%q)", term.Key, term.Canonical)
		}
	}
	if v[docs.KeyScheddHost] != "ap2001.chtc.wisc.edu" || v[docs.KeyFacilityName] != "CHTC" || v[docs.KeyIssuerURL] != "https://iri.chtc.wisc.edu/issuer" {
		t.Errorf("remote values: %v", v)
	}
	md := docs.Replacer(v).Replace("https://iri.example.org/issuer and https://iri.example.org/api/v2")
	if md != "https://iri.chtc.wisc.edu/issuer and https://iri.chtc.wisc.edu/api/v2" {
		t.Errorf("replaced: %q", md)
	}

	local := DocsValues(load(params()))
	if local[docs.KeyIssuerURL] != "" {
		t.Errorf("issuer URL outside REMOTE: %q", local[docs.KeyIssuerURL])
	}

	for name, c := range map[string]struct {
		kv   []string
		want string
	}{
		"schedd address": {[]string{"IRI_SCHEDD_NAME", "", "IRI_SCHEDD_ADDRESS", "<ap.chtc.test:9618?sock=schedd>"}, "ap.chtc.test"},
		"name only":      {[]string{"IRI_SCHEDD_NAME", "ap3.chtc.test"}, "ap3.chtc.test"},
		"this host":      {[]string{"IRI_SCHEDD_NAME", "", "FULL_HOSTNAME", "me.chtc.test"}, "me.chtc.test"},
	} {
		if got := scheddHost(load(params(c.kv...))); got != c.want {
			t.Errorf("%s: schedd host %q, want %q", name, got, c.want)
		}
	}
}

type mapParams map[string]string

func (m mapParams) Get(k string) (string, bool) {
	v, ok := m[k]
	return v, ok && v != ""
}

// TestDocsShipped: the web interface serves every page of the embedded
// documentation, and the design notes are not among them.
func TestDocsShipped(t *testing.T) {
	d := &Docs{FS: docs.FS}
	if _, _, ok := d.page("", ""); !ok {
		t.Fatal("no index")
	}
	n := 0
	err := fs.WalkDir(docs.FS, ".", func(name string, de fs.DirEntry, err error) error {
		if err != nil || de.IsDir() || name == "README.md" {
			return err
		}
		section, file, _ := strings.Cut(name, "/")
		slug, isMD := strings.CutSuffix(file, ".md")
		if !isMD || strings.Contains(slug, "/") {
			t.Errorf("%s: not a section's Markdown page", name)
			return nil
		}
		if _, _, ok := d.page(section, slug); !ok {
			t.Errorf("%s is not served", name)
		}
		n++
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if n < 20 {
		t.Fatalf("served %d pages, want at least 20", n)
	}
	if _, err := fs.Stat(docs.FS, "design_notes"); err == nil {
		t.Error("the embedded documentation holds design_notes")
	}
	if _, _, ok := d.page("design_notes", "DESIGN"); ok {
		t.Error("design_notes/DESIGN is served")
	}
}
