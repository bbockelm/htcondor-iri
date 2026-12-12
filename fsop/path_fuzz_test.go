package fsop

import (
	"errors"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
)

func TestMapPath(t *testing.T) {
	for _, tc := range []struct {
		root, p, want string
		err           error
	}{
		{"/fac/home", "/fac/home", ".", nil},
		{"/fac/home/", "/fac/home/", ".", nil},
		{"/fac/home", "/fac/home/alice/x.txt", "alice/x.txt", nil},
		{"/fac/home", "//fac//home/./alice//x.txt/", "alice/x.txt", nil},
		{"/", "/etc/passwd", "etc/passwd", nil},
		{"/", "/", ".", nil},
		{"/fac/home", "/fac/homer/x", "", errOutside},
		{"/fac/home", "/fac", "", errOutside},
		{"/fac/home", "/etc/passwd", "", errOutside},
		{"/fac/home", "/fac/home/../home/x", "", errDotDot},
		{"/fac/home", "/fac/home/a/..", "", errDotDot},
		{"/fac/home", "fac/home/x", "", errNotAbsolute},
		{"/fac/home", "", "", errNotAbsolute},
		{"/fac/home", "/fac/home/a\x00b", "", errNUL},
		{"fac", "/fac/x", "", errNotAbsolute},
		{"/fac/../etc", "/etc/x", "", errDotDot},
	} {
		got, err := MapPath(tc.root, tc.p)
		if got != tc.want || !errors.Is(err, tc.err) {
			t.Errorf("MapPath(%q, %q) = %q, %v; want %q, %v", tc.root, tc.p, got, err, tc.want, tc.err)
		}
	}
}

// FuzzMapPath checks that a mapped path is always local to the root and
// names the same location, and that a path lexically beneath the root with
// no ".." is always accepted.
func FuzzMapPath(f *testing.F) {
	for _, s := range [][2]string{
		{"/fac/home", "/fac/home/alice"},
		{"/fac/home", "/fac/home/../etc"},
		{"/", "/x/./y//z/"},
		{"/fac/home", "/fac/homer"},
		{"/a", "/a/.../b"},
		{"/a", "/a/b/.."},
		{"/a//b/", "/a/b/c\x00"},
		{"/a", "/a/c:/x"},
		{"/a", "/a/\\..\\x"},
	} {
		f.Add(s[0], s[1])
	}
	f.Fuzz(func(t *testing.T, root, p string) {
		rel, err := MapPath(root, p)
		if err != nil {
			if rel != "" {
				t.Fatalf("error %v with result %q", err, rel)
			}
			// Anything absolute, NUL-free and ".."-free that lies
			// beneath a valid root must be accepted.
			cr, rerr := cleanRoot(root)
			if rerr == nil && strings.HasPrefix(p, "/") && !strings.Contains(p, "\x00") && !hasDotDot(p) {
				c := path.Clean(p)
				if c == cr || strings.HasPrefix(c, strings.TrimSuffix(cr, "/")+"/") {
					t.Fatalf("MapPath(%q, %q) refused a path beneath the root: %v", root, p, err)
				}
			}
			return
		}
		if rel != "." {
			if !filepath.IsLocal(rel) || path.Clean(rel) != rel || strings.HasPrefix(rel, "/") {
				t.Fatalf("MapPath(%q, %q) = %q, not a clean local path", root, p, rel)
			}
		}
		for _, c := range strings.Split(rel, "/") {
			if c == ".." || c == "" {
				t.Fatalf("MapPath(%q, %q) = %q has component %q", root, p, rel, c)
			}
		}
		if strings.Contains(p, "\x00") || hasDotDot(p) || !strings.HasPrefix(p, "/") {
			t.Fatalf("MapPath(%q, %q) accepted a path it must refuse", root, p)
		}
		if back := FacilityPath(root, rel); back != path.Clean(p) {
			t.Fatalf("FacilityPath(%q, %q) = %q, want %q", root, rel, back, path.Clean(p))
		}
	})
}

// FuzzStatConfined runs stat, following links, on arbitrary paths in a root
// whose links lead out of it in every way the tests know, and checks that
// whatever it finds is inside the root.
func FuzzStatConfined(f *testing.F) {
	for _, s := range []string{"a.txt", "absdir/secret.txt", "reldir/secret.txt", "relfile", "d/../a.txt", "deep/er/up", "loop1/x", "self", "d/inner-abs/a.txt", "..", "./d/a.txt"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		fx := newFixture(t)
		populate(t, fx)
		outside := map[uint64]bool{}
		_ = filepath.WalkDir(fx.outside, func(p string, _ os.DirEntry, err error) error {
			if err == nil {
				if info, err := os.Stat(p); err == nil {
					outside[uint64(statOf(info).Ino)] = true
				}
			}
			return nil
		})
		for _, deref := range []bool{false, true} {
			res, err := fx.run(&StatRequest{Path: facRoot + "/" + s, Dereference: deref})
			if err != nil {
				continue
			}
			if st := res.Output.(FileStat); outside[uint64(st.Ino)] {
				t.Fatalf("stat %q (deref %v) reached an inode outside the root", s, deref)
			}
		}
	})
}
