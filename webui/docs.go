package webui

import (
	"io/fs"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/bbockelm/htcondor-iri/docs"
)

// Docs is the documentation the web interface renders: README.md, the
// index, and the Markdown pages of the sections in docSections, with the
// canonical example values replaced by this deployment's.
type Docs struct {
	// FS holds README.md and <section>/<page>.md.
	FS fs.FS
	// Values are this deployment's values for docs.Vocabulary. A key
	// missing or mapped to "" leaves its canonical value as written.
	Values map[docs.Key]string
}

// docSections are the directories of FS the pages are read from.
var docSections = []string{"using", "operating", "design_notes"}

// slugRE is a page name: the file name without .md.
var slugRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

// page returns a page's title and Markdown with the replacements made:
// README.md for section and slug "", else <section>/<slug>.md.
func (d *Docs) page(section, slug string) (string, string, bool) {
	if d == nil || d.FS == nil {
		return "", "", false
	}
	name := "README.md"
	if section != "" || slug != "" {
		if !slices.Contains(docSections, section) || !slugRE.MatchString(slug) {
			return "", "", false
		}
		name = section + "/" + slug + ".md"
	}
	raw, err := fs.ReadFile(d.FS, name)
	if err != nil {
		return "", "", false
	}
	md := docs.Replacer(d.Values).Replace(string(raw))
	return title(md, slug), md, true
}

// title is the page's first level-one heading, else its slug.
func title(md, slug string) string {
	for line := range strings.SplitSeq(md, "\n") {
		if t, ok := strings.CutPrefix(strings.TrimSpace(line), "# "); ok {
			return strings.TrimSpace(t)
		}
	}
	return slug
}

func (s *Server) handleDocIndex(w http.ResponseWriter, _ *http.Request) {
	s.writeDoc(w, "", "")
}

func (s *Server) handleDocPage(w http.ResponseWriter, r *http.Request) {
	s.writeDoc(w, r.PathValue("section"), r.PathValue("page"))
}

func (s *Server) writeDoc(w http.ResponseWriter, section, slug string) {
	t, md, ok := s.o.Docs.page(section, slug)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such page"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"section": section, "slug": slug, "title": t, "markdown": md})
}
