package fsop

import (
	"errors"
	"path"
	"strings"
)

var (
	errNotAbsolute = errors.New("path is not absolute")
	errDotDot      = errors.New(`path contains a ".." component`)
	errNUL         = errors.New("path contains a NUL byte")
	errOutside     = errors.New("path is outside the filesystem root")
)

// cleanRoot validates and cleans the facility path of a root.
func cleanRoot(rootPath string) (string, error) {
	if !strings.HasPrefix(rootPath, "/") {
		return "", errNotAbsolute
	}
	if strings.IndexByte(rootPath, 0) >= 0 {
		return "", errNUL
	}
	if hasDotDot(rootPath) {
		return "", errDotDot
	}
	return path.Clean(rootPath), nil
}

// MapPath maps the absolute facility path p to a path relative to the root
// whose facility path is rootPath, in the form os.Root methods take: "."
// for the root itself, else slash-separated components with no "." or ".."
// components.
//
// p must be absolute, must not contain NUL or any ".." component, and must
// lie lexically beneath rootPath. Repeated slashes, "." components and a
// trailing slash are cleaned away. Symbolic links are not resolved here:
// os.Root refuses any that lead out of the root when the result is used.
func MapPath(rootPath, p string) (string, error) {
	root, err := cleanRoot(rootPath)
	if err != nil {
		return "", err
	}
	if !strings.HasPrefix(p, "/") {
		return "", errNotAbsolute
	}
	if strings.IndexByte(p, 0) >= 0 {
		return "", errNUL
	}
	if hasDotDot(p) {
		return "", errDotDot
	}
	clean := path.Clean(p)
	if clean == root {
		return ".", nil
	}
	prefix := root
	if prefix != "/" {
		prefix += "/"
	}
	rel, ok := strings.CutPrefix(clean, prefix)
	if !ok || rel == "" {
		return "", errOutside
	}
	return rel, nil
}

// FacilityPath is the inverse of MapPath.
func FacilityPath(rootPath, rel string) string {
	root, err := cleanRoot(rootPath)
	if err != nil {
		root = path.Clean("/" + rootPath)
	}
	if rel == "." || rel == "" {
		return root
	}
	return path.Join(root, rel)
}

func hasDotDot(p string) bool {
	for _, c := range strings.Split(p, "/") {
		if c == ".." {
			return true
		}
	}
	return false
}
