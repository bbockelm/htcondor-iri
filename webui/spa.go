package webui

import (
	"io/fs"
	"net/http"
	"path"
	"strings"
)

// spa serves a Next.js static export.
//
// A route with dynamic segments (app/docs/[section]/[page]) is exported
// once, for the placeholder parameter "_" (docs/_/_.html); the page reads
// the real values from the URL. So a request is answered, in order, by:
//
//  1. the file at that path (assets, and pages requested by file name);
//  2. the path plus .html (/activity is activity.html);
//  3. the dynamic route it matches, each segment either literal or "_"
//     (for the page, its .txt payload, and Next's segment payloads);
//  4. 404.html, with status 404.
type spa struct {
	fsys fs.FS
}

func (h spa) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	name := resolve(h.fsys, strings.TrimPrefix(r.URL.Path, "/"))
	if name == "" {
		h.notFound(w, r)
		return
	}
	if strings.HasPrefix(name, "_next/static/") {
		// Content-hashed file names.
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "no-cache")
	}
	http.ServeFileFS(w, r, h.fsys, name)
}

func (h spa) notFound(w http.ResponseWriter, r *http.Request) {
	page, err := fs.ReadFile(h.fsys, "404.html")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusNotFound)
	if r.Method != http.MethodHead {
		_, _ = w.Write(page)
	}
}

// resolve maps a URL path (without its leading slash) to a file of the
// export, or "" when none answers it.
func resolve(fsys fs.FS, p string) string {
	if p == "" {
		p = "index.html"
	}
	if !safePath(p) {
		return ""
	}
	if isFile(fsys, p) {
		return p
	}
	if !strings.Contains(path.Base(p), ".") && isFile(fsys, p+".html") {
		return p + ".html"
	}
	return dynamicRoute(fsys, p)
}

// dynamicRoute matches p against the export's placeholder pages: each
// directory segment is taken literally when a directory of that name
// exists, and as "_" otherwise. The last segment names a file in that
// directory (Next's segment payloads, __next.*.txt), a page's RSC payload
// (x.txt, as _.txt), or a page (x, as x.html or _.html).
func dynamicRoute(fsys fs.FS, p string) string {
	segs := strings.Split(p, "/")
	dir := segs[:len(segs)-1]
	last := segs[len(segs)-1]
	var out []string
	for _, seg := range dir {
		switch {
		case isDir(fsys, path.Join(append(out, seg)...)):
			out = append(out, seg)
		case isDir(fsys, path.Join(append(out, "_")...)):
			out = append(out, "_")
		default:
			return ""
		}
	}
	// Parameters may contain dots (job id 12.0), so any last segment that
	// is not a payload request may name a page.
	cands := []string{last}
	switch {
	case strings.HasPrefix(last, "__next."):
	case strings.HasSuffix(last, ".txt"):
		cands = append(cands, "_.txt")
	default:
		cands = append(cands, last+".html", "_.html")
	}
	for _, c := range cands {
		if f := path.Join(append(out, c)...); isFile(fsys, f) {
			return f
		}
	}
	return ""
}

// safePath accepts a relative, clean path with no ".." element.
func safePath(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") || strings.ContainsRune(p, 0) || path.Clean(p) != p {
		return false
	}
	for _, e := range strings.Split(p, "/") {
		if e == ".." || e == "" {
			return false
		}
	}
	return true
}

func isFile(fsys fs.FS, name string) bool {
	st, err := fs.Stat(fsys, name)
	return err == nil && st.Mode().IsRegular()
}

func isDir(fsys fs.FS, name string) bool {
	st, err := fs.Stat(fsys, name)
	return err == nil && st.IsDir()
}
