package docs

import (
	"bytes"
	"fmt"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/text"
)

// page is one parsed Markdown file.
type page struct {
	fsys    fs.FS
	name    string // path within fsys
	src     []byte
	doc     ast.Node
	anchors map[string]bool
}

var md = goldmark.New(goldmark.WithExtensions(extension.GFM))

func parse(t *testing.T, fsys fs.FS, name string) *page {
	t.Helper()
	src, err := fs.ReadFile(fsys, name)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	p := &page{fsys: fsys, name: name, src: src}
	p.doc = md.Parser().Parse(text.NewReader(src))
	p.anchors = anchors(p.doc, src)
	return p
}

// embedded parses every Markdown file in FS.
func embedded(t *testing.T) map[string]*page {
	t.Helper()
	pages := map[string]*page{}
	err := fs.WalkDir(FS, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && strings.HasSuffix(name, ".md") {
			pages[name] = parse(t, FS, name)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return pages
}

// repoPages parses the repository's top-level Markdown files, which link
// into the tree on disk rather than within FS.
func repoPages(t *testing.T) []*page {
	t.Helper()
	root := os.DirFS("..")
	return []*page{parse(t, root, "README.md"), parse(t, root, "AGENTS.md")}
}

// designNotes parses the Markdown files of design_notes on disk, which FS
// leaves out. Their links resolve in the docs directory on disk.
func designNotes(t *testing.T) []*page {
	t.Helper()
	dir := os.DirFS(".")
	names, err := fs.Glob(dir, "design_notes/*.md")
	if err != nil {
		t.Fatal(err)
	}
	if len(names) < 3 {
		t.Fatalf("design_notes holds %d pages, want at least 3", len(names))
	}
	var out []*page
	for _, n := range names {
		out = append(out, parse(t, dir, n))
	}
	return out
}

// onDisk is every page the tests check besides FS's.
func onDisk(t *testing.T) []*page {
	t.Helper()
	return append(repoPages(t), designNotes(t)...)
}

// plain is the text of n's inline content.
func plain(n ast.Node, src []byte) string {
	var b strings.Builder
	_ = ast.Walk(n, func(c ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch c := c.(type) {
		case *ast.Text:
			b.Write(c.Segment.Value(src))
		case *ast.String:
			b.Write(c.Value)
		}
		return ast.WalkContinue, nil
	})
	return b.String()
}

// slug is GitHub's anchor for a heading: lower case, only letters, digits,
// spaces, hyphens and underscores kept, spaces turned into hyphens.
func slug(heading string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(heading) {
		switch {
		case r == ' ':
			b.WriteByte('-')
		case r == '-' || r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
		}
	}
	return b.String()
}

// anchors lists the heading anchors of a page, with GitHub's -1, -2
// suffixes for repeated headings.
func anchors(doc ast.Node, src []byte) map[string]bool {
	out := map[string]bool{}
	seen := map[string]int{}
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if h, ok := n.(*ast.Heading); ok && entering {
			s := slug(plain(h, src))
			if k := seen[s]; k > 0 {
				out[fmt.Sprintf("%s-%d", s, k)] = true
			} else {
				out[s] = true
			}
			seen[s]++
			return ast.WalkSkipChildren, nil
		}
		return ast.WalkContinue, nil
	})
	return out
}

// links lists the destinations of a page's links and images.
func links(p *page) []string {
	var out []string
	_ = ast.Walk(p.doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch n := n.(type) {
		case *ast.Link:
			out = append(out, string(n.Destination))
		case *ast.Image:
			out = append(out, string(n.Destination))
		}
		return ast.WalkContinue, nil
	})
	return out
}

var schemeRE = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*:`)

// checkLinks checks that every relative link of p names a file in p.fsys
// and, with a fragment into a Markdown page, one of its headings. It
// returns the number of relative links and of fragments checked.
func checkLinks(t *testing.T, p *page, parsed map[string]*page) (files, frags int) {
	t.Helper()
	for _, dest := range links(p) {
		if dest == "" {
			t.Errorf("%s: empty link", p.name)
			continue
		}
		if file, ok := strings.CutPrefix(dest, RepoURL); ok {
			// A link to the repository on GitHub names a file in the
			// checkout.
			file, _, _ = strings.Cut(file, "#")
			if _, err := os.Stat(path.Join("..", file)); err != nil {
				t.Errorf("%s: link %q: %v", p.name, dest, err)
			}
			files++
			continue
		}
		if schemeRE.MatchString(dest) {
			continue
		}
		target, frag, _ := strings.Cut(dest, "#")
		target, err := url.PathUnescape(target)
		if err != nil {
			t.Errorf("%s: link %q: %v", p.name, dest, err)
			continue
		}
		name := p.name
		if target != "" {
			if strings.HasPrefix(target, "/") {
				t.Errorf("%s: link %q is absolute; write it relative to the page", p.name, dest)
				continue
			}
			name = path.Join(path.Dir(p.name), target)
			if name == ".." || strings.HasPrefix(name, "../") {
				t.Errorf("%s: link %q leaves the documentation tree", p.name, dest)
				continue
			}
			st, err := fs.Stat(p.fsys, name)
			if err != nil {
				t.Errorf("%s: link %q: %v", p.name, dest, err)
				continue
			}
			if st.IsDir() {
				t.Errorf("%s: link %q names a directory; link a page", p.name, dest)
				continue
			}
			files++
		}
		if frag == "" {
			continue
		}
		if !strings.HasSuffix(name, ".md") {
			t.Errorf("%s: link %q has a fragment into a file that is not Markdown", p.name, dest)
			continue
		}
		tp := parsed[name]
		if tp == nil || tp.fsys != p.fsys {
			tp = parse(t, p.fsys, name)
		}
		if !tp.anchors[frag] {
			t.Errorf("%s: link %q: %s has no heading with anchor %q", p.name, dest, name, frag)
		}
		frags++
	}
	return files, frags
}

// The index and every section a reader is pointed at from outside.
var requiredPages = []string{
	"README.md",
	"using/overview.md",
	"using/tokens.md",
	"using/clients.md",
	"using/jobs.md",
	"using/filesystem.md",
	"using/errors.md",
	"operating/install.md",
	"operating/colocated.md",
	"operating/offhost.md",
	"operating/ce.md",
	"operating/htcondordb.md",
	"operating/authentication.md",
	"operating/accounts.md",
	"operating/incidents.md",
	"operating/configuration.md",
	"operating/troubleshooting.md",
	"operating/upgrades.md",
}

func TestPages(t *testing.T) {
	pages := embedded(t)
	for _, name := range requiredPages {
		if pages[name] == nil {
			t.Errorf("page %s is missing", name)
		}
	}
	if len(pages) < len(requiredPages) {
		t.Fatalf("FS holds %d Markdown pages, want at least %d", len(pages), len(requiredPages))
	}
	checked := 0
	disk := onDisk(t)
	for _, p := range append(slices.Collect(maps.Values(pages)), disk...) {
		if !utf8.Valid(p.src) {
			t.Errorf("%s: not UTF-8", p.name)
		}
		if bytes.HasPrefix(p.src, []byte("---")) || bytes.HasPrefix(p.src, []byte("+++")) {
			t.Errorf("%s: starts with front matter", p.name)
		}
		if bytes.Contains(p.src, []byte("\r")) {
			t.Errorf("%s: has carriage returns", p.name)
		}
		h, ok := p.doc.FirstChild().(*ast.Heading)
		if !ok || h.Level != 1 {
			t.Errorf("%s: does not start with a level-1 heading (the page title)", p.name)
		} else if plain(h, p.src) == "" {
			t.Errorf("%s: empty title", p.name)
		}
		n := 0
		_ = ast.Walk(p.doc, func(c ast.Node, entering bool) (ast.WalkStatus, error) {
			if entering {
				if h, ok := c.(*ast.Heading); ok && h.Level == 1 && c != p.doc.FirstChild() {
					t.Errorf("%s: more than one level-1 heading (%q)", p.name, plain(h, p.src))
				}
				if _, ok := c.(*ast.HTMLBlock); ok {
					t.Errorf("%s: raw HTML block", p.name)
				}
				n++
			}
			return ast.WalkContinue, nil
		})
		if n < 3 {
			t.Errorf("%s: parses to %d nodes; is it empty?", p.name, n)
		}
		checked++
	}
	if want := len(pages) + len(disk); checked != want {
		t.Fatalf("checked %d pages, want %d", checked, want)
	}
}

func TestLinks(t *testing.T) {
	pages := embedded(t)
	var files, frags int
	for _, p := range append(slices.Collect(maps.Values(pages)), onDisk(t)...) {
		f, a := checkLinks(t, p, pages)
		files += f
		frags += a
	}
	t.Logf("checked %d relative links and %d fragments", files, frags)
	if files < 50 || frags < 10 {
		t.Fatalf("checked only %d relative links and %d fragments; is the link walk broken?", files, frags)
	}
}

// TestIndexLinksEveryPage: README.md is the table of contents. It links
// the pages in FS relatively and the design notes on GitHub.
func TestIndexLinksEveryPage(t *testing.T) {
	pages := embedded(t)
	index := pages["README.md"]
	linked := map[string]bool{}
	for _, dest := range links(index) {
		target, _, _ := strings.Cut(dest, "#")
		if file, ok := strings.CutPrefix(target, RepoURL+"docs/"); ok {
			linked[file] = true
		} else if target != "" && !schemeRE.MatchString(target) {
			linked[path.Clean(target)] = true
		}
	}
	for _, p := range designNotes(t) {
		if !linked[p.name] {
			t.Errorf("README.md does not link %s on GitHub", p.name)
		}
	}
	n := 0
	for name := range pages {
		if name == "README.md" {
			continue
		}
		n++
		if !linked[name] {
			t.Errorf("README.md does not link %s", name)
		}
	}
	if n < len(requiredPages)-1 {
		t.Fatalf("only %d pages besides the index", n)
	}
}

// TestEmbeddedSet: FS holds the index and the sections, and not the
// design notes.
func TestEmbeddedSet(t *testing.T) {
	entries, err := fs.ReadDir(FS, ".")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		got = append(got, e.Name())
	}
	want := append([]string{"README.md"}, Sections...)
	sort.Strings(got)
	sort.Strings(want)
	if !slices.Equal(got, want) {
		t.Errorf("FS holds %v, want %v", got, want)
	}
	if _, err := fs.Stat(FS, "design_notes"); err == nil {
		t.Error("FS holds design_notes")
	}
	if _, err := os.Stat("design_notes/DESIGN.md"); err != nil {
		t.Errorf("design_notes/DESIGN.md is not on disk: %v", err)
	}
}

// headerFileRE is the one way a shell example may write a bearer token:
// printf, a shell builtin, writing the header to a file.
var headerFileRE = regexp.MustCompile(`^\(?(umask 077; )?printf 'Authorization: Bearer %s\\n' "[^"]+" > ~/\.[a-z-]+\)?$`)

// TestNoTokenInArguments: no shell example puts a bearer token in a
// command's arguments, where the process list shows it.
func TestNoTokenInArguments(t *testing.T) {
	pages := embedded(t)
	n := 0
	for _, p := range append(slices.Collect(maps.Values(pages)), onDisk(t)...) {
		_ = ast.Walk(p.doc, func(c ast.Node, entering bool) (ast.WalkStatus, error) {
			cb, ok := c.(*ast.FencedCodeBlock)
			if !entering || !ok {
				return ast.WalkContinue, nil
			}
			switch string(cb.Language(p.src)) {
			case "sh", "bash", "shell", "console":
			default:
				return ast.WalkContinue, nil
			}
			for line := range strings.SplitSeq(string(cb.Lines().Value(p.src)), "\n") {
				line = strings.TrimSpace(line)
				if !strings.Contains(line, "Bearer") && !strings.Contains(line, "oauth2-bearer") {
					continue
				}
				n++
				if !headerFileRE.MatchString(line) {
					t.Errorf("%s: %q puts a token in a command's arguments; write the header to a file with printf and use curl -H @file", p.name, line)
				}
			}
			return ast.WalkContinue, nil
		})
	}
	if n < 5 {
		t.Fatalf("found %d shell lines that write a bearer token; is the walk broken?", n)
	}
}

func TestVocabularyOrder(t *testing.T) {
	if len(Vocabulary) == 0 {
		t.Fatal("empty vocabulary")
	}
	for i, a := range Vocabulary {
		if a.Canonical == "" || a.Key == "" {
			t.Errorf("term %d is incomplete: %+v", i, a)
		}
		for _, b := range Vocabulary[i+1:] {
			if strings.Contains(b.Canonical, a.Canonical) {
				t.Errorf("%q comes before %q, which contains it", a.Canonical, b.Canonical)
			}
		}
	}
}

var (
	// exampleHostRE finds example host names that look like deployment
	// values: an iri, ap or ce host under example.org or example.com.
	exampleHostRE = regexp.MustCompile(`(?i)\b(?:iri|ap|ce)[a-z0-9-]*(?:\\?\.[a-z0-9-]+)*\\?\.example\\?\.(?:org|com)\b`)
	// glued finds a canonical URL with more host or a port after it,
	// which replacing the URL would break.
	glued = regexp.MustCompile(`https://iri\.example\.org(?::[0-9]|[A-Za-z0-9_-]|\.[A-Za-z0-9])`)
	// prefixed finds the canonical host as the tail of a longer name.
	prefixed = regexp.MustCompile(`[A-Za-z0-9.-]ap\.example\.org`)
)

func TestVocabularyUse(t *testing.T) {
	pages := embedded(t)
	all := append(slices.Collect(maps.Values(pages)), onDisk(t)...)
	sort.Slice(all, func(i, j int) bool { return all[i].name < all[j].name })
	used := map[string]int{}
	for _, p := range all {
		s := string(p.src)
		for _, m := range glued.FindAllString(s, -1) {
			t.Errorf("%s: %q: the canonical URL must stand alone (put a port in IRI_PUBLIC_URL, not after it)", p.name, m)
		}
		for _, m := range prefixed.FindAllString(s, -1) {
			t.Errorf("%s: %q: ap.example.org must not be the tail of another host name", p.name, m)
		}
		for _, term := range Vocabulary {
			used[term.Canonical] += strings.Count(s, term.Canonical)
			s = strings.ReplaceAll(s, term.Canonical, "\x00")
		}
		for _, m := range exampleHostRE.FindAllString(s, -1) {
			t.Errorf("%s: example host %q is not in the vocabulary; use one of its values, or a host that does not start with iri, ap or ce", p.name, m)
		}
	}
	for _, term := range Vocabulary {
		if used[term.Canonical] == 0 {
			t.Errorf("vocabulary value %q is used on no page", term.Canonical)
		}
	}
}

func TestReplacer(t *testing.T) {
	in := "Example Facility at https://iri.example.org/api/v2, issuer https://iri.example.org/issuer, schedd ap.example.org."
	got := Replacer(map[Key]string{
		KeyPublicURL:    "https://iri.chtc.wisc.edu/",
		KeyIssuerURL:    "https://iri.chtc.wisc.edu/tokens",
		KeyScheddHost:   "ap2001.chtc.wisc.edu",
		KeyFacilityName: "CHTC",
	}).Replace(in)
	want := "CHTC at https://iri.chtc.wisc.edu/api/v2, issuer https://iri.chtc.wisc.edu/tokens, schedd ap2001.chtc.wisc.edu."
	if got != want {
		t.Errorf("Replace:\n got %q\nwant %q", got, want)
	}

	// Without an issuer URL, the public URL replaces its prefix: the
	// issuer's default location.
	got = Replacer(map[Key]string{KeyPublicURL: "https://iri.chtc.wisc.edu"}).Replace(in)
	want = "Example Facility at https://iri.chtc.wisc.edu/api/v2, issuer https://iri.chtc.wisc.edu/issuer, schedd ap.example.org."
	if got != want {
		t.Errorf("Replace with only the public URL:\n got %q\nwant %q", got, want)
	}

	if got := Replacer(nil).Replace(in); got != in {
		t.Errorf("Replace with no values changed the text: %q", got)
	}
}
