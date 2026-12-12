package webui

import (
	"cmp"
	"io/fs"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strings"
)

// Docs is the documentation the web interface renders: Markdown pages in
// the sections listed in docSections, whose canonical example values are
// replaced with this deployment's.
type Docs struct {
	// FS holds <section>/<page>.md.
	FS fs.FS
	// Replacements map the canonical example values the pages use to this
	// deployment's values. Entries with an empty value are skipped.
	Replacements []Replacement
}

// Replacement is one canonical example value and what replaces it.
type Replacement struct {
	Example string
	Value   string
}

// docSections are the rendered sections, in order, with their titles.
var docSections = []struct{ Name, Title string }{
	{"using", "Using the API"},
	{"operating", "Operating the server"},
}

// docPage is one page of the index.
type docPage struct {
	Slug  string `json:"slug"`
	Title string `json:"title"`
}

type docSection struct {
	Name  string    `json:"name"`
	Title string    `json:"title"`
	Pages []docPage `json:"pages"`
}

// slugRE is a page name: the file name without .md.
var slugRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

// docIndex lists the pages of each section: README or index first, then
// by file name.
func (d *Docs) index() []docSection {
	out := []docSection{}
	if d == nil || d.FS == nil {
		return out
	}
	for _, sec := range docSections {
		ents, err := fs.ReadDir(d.FS, sec.Name)
		if err != nil {
			continue
		}
		s := docSection{Name: sec.Name, Title: sec.Title, Pages: []docPage{}}
		for _, e := range ents {
			slug, ok := strings.CutSuffix(e.Name(), ".md")
			if e.IsDir() || !ok || !slugRE.MatchString(slug) {
				continue
			}
			raw, err := fs.ReadFile(d.FS, path.Join(sec.Name, e.Name()))
			if err != nil {
				continue
			}
			s.Pages = append(s.Pages, docPage{Slug: slug, Title: title(raw, slug)})
		}
		first := func(p docPage) int {
			if strings.EqualFold(p.Slug, "README") || strings.EqualFold(p.Slug, "index") {
				return 0
			}
			return 1
		}
		slices.SortFunc(s.Pages, func(a, b docPage) int { return cmp.Or(cmp.Compare(first(a), first(b)), cmp.Compare(a.Slug, b.Slug)) })
		out = append(out, s)
	}
	return out
}

// page returns one page's title and Markdown, with the replacements made.
func (d *Docs) page(section, slug string) (string, string, bool) {
	if d == nil || d.FS == nil || !slugRE.MatchString(slug) {
		return "", "", false
	}
	known := false
	for _, s := range docSections {
		known = known || s.Name == section
	}
	if !known {
		return "", "", false
	}
	raw, err := fs.ReadFile(d.FS, section+"/"+slug+".md")
	if err != nil {
		return "", "", false
	}
	md := d.replacer().Replace(string(raw))
	return title([]byte(md), slug), md, true
}

// replacer makes the replacements, longest example first, so an example
// that contains another (the issuer URL contains the public URL) wins.
func (d *Docs) replacer() *strings.Replacer {
	rs := slices.Clone(d.Replacements)
	rs = slices.DeleteFunc(rs, func(r Replacement) bool { return r.Example == "" || r.Value == "" })
	slices.SortStableFunc(rs, func(a, b Replacement) int { return cmp.Compare(len(b.Example), len(a.Example)) })
	pairs := make([]string, 0, 2*len(rs))
	for _, r := range rs {
		pairs = append(pairs, r.Example, r.Value)
	}
	return strings.NewReplacer(pairs...)
}

// title is the page's first level-one heading, else its slug.
func title(md []byte, slug string) string {
	for _, line := range strings.Split(string(md), "\n") {
		if t, ok := strings.CutPrefix(strings.TrimSpace(line), "# "); ok {
			return strings.TrimSpace(t)
		}
	}
	return slug
}

func (s *Server) handleDocIndex(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"sections": s.o.Docs.index()})
}

func (s *Server) handleDocPage(w http.ResponseWriter, r *http.Request) {
	section, slug := r.PathValue("section"), r.PathValue("page")
	t, md, ok := s.o.Docs.page(section, slug)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such page"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"section": section, "slug": slug, "title": t, "markdown": md})
}
