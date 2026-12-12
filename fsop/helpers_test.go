package fsop

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// facRoot is the facility path the test root is served at. It differs from
// the local directory, so tests catch a path used in the wrong space.
const facRoot = "/fac/home"

const secret = "TOP SECRET outside the root\n"

type fixture struct {
	t       *testing.T
	base    string // temporary directory holding root and outside
	dir     string // local directory opened as the root
	outside string // a sibling of dir holding files that must stay untouched
	root    *os.Root
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, base: base, dir: filepath.Join(base, "root"), outside: filepath.Join(base, "outside")}
	for _, d := range []string{f.dir, f.outside, filepath.Join(f.outside, "d"), filepath.Join(f.outside, "sub")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{"secret.txt", "a.txt", "d/a.txt", "sub/b.txt"} {
		if err := os.WriteFile(filepath.Join(f.outside, p), []byte(secret), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	f.root, err = os.OpenRoot(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.root.Close() })
	return f
}

func (f *fixture) local(rel string) string { return filepath.Join(f.dir, filepath.FromSlash(rel)) }

// p is the facility path of rel.
func (f *fixture) p(rel string) string {
	if rel == "." || rel == "" {
		return facRoot
	}
	return facRoot + "/" + rel
}

func (f *fixture) write(rel, content string) {
	f.t.Helper()
	if err := os.MkdirAll(filepath.Dir(f.local(rel)), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(f.local(rel), []byte(content), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) mkdir(rel string) {
	f.t.Helper()
	if err := os.MkdirAll(f.local(rel), 0o755); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) symlink(target, rel string) {
	f.t.Helper()
	if err := os.Symlink(target, f.local(rel)); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) read(rel string) string {
	f.t.Helper()
	b, err := os.ReadFile(f.local(rel))
	if err != nil {
		f.t.Fatal(err)
	}
	return string(b)
}

func (f *fixture) exists(rel string) bool {
	_, err := os.Lstat(f.local(rel))
	return err == nil
}

// run performs args with default limits.
func (f *fixture) run(args OpArgs) (Result, error) {
	return f.runLimits(args, Limits{}, nil)
}

func (f *fixture) runLimits(args OpArgs, l Limits, content []byte) (Result, error) {
	f.t.Helper()
	req, err := NewRequest(facRoot, l, args)
	if err != nil {
		f.t.Fatal(err)
	}
	if content != nil {
		req.Content = strings.NewReader(string(content))
	}
	return Run(f.root, facRoot, req)
}

func (f *fixture) mustRun(args OpArgs) Result {
	f.t.Helper()
	res, err := f.run(args)
	if err != nil {
		f.t.Fatalf("%s: %v", args.Op(), err)
	}
	return res
}

// snapshot records everything under the outside directory.
func (f *fixture) snapshot() map[string]string {
	f.t.Helper()
	m := map[string]string{}
	err := filepath.WalkDir(f.outside, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		v := info.Mode().String()
		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			t, _ := os.Readlink(p)
			v += " -> " + t
		case info.Mode().IsRegular():
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			h := sha256.Sum256(b)
			v += " " + hex.EncodeToString(h[:])
		}
		m[p] = v
		return nil
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return m
}

func (f *fixture) assertOutsideUnchanged(before map[string]string) {
	f.t.Helper()
	after := f.snapshot()
	for k, v := range before {
		if after[k] != v {
			f.t.Errorf("outside %s changed: %q -> %q", k, v, after[k])
		}
	}
	for k := range after {
		if _, ok := before[k]; !ok {
			f.t.Errorf("outside %s created", k)
		}
	}
}

// carriesOutside reports whether res carries the outside secret in any encoding the
// operations use.
func carriesOutside(t *testing.T, res Result) bool {
	t.Helper()
	b, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	sum := sha256.Sum256([]byte(secret))
	for _, needle := range []string{"TOP SECRET", "VE9QIFNFQ1JFV", hex.EncodeToString(sum[:])} {
		if strings.Contains(s, needle) {
			return true
		}
	}
	return false
}

func wantKind(t *testing.T, err error, k Kind) {
	t.Helper()
	if err == nil {
		t.Fatalf("got success, want %v error", k)
	}
	if got := KindOf(err); got != k {
		t.Fatalf("got %v error (%v), want %v", got, err, k)
	}
}

func ptr[T any](v T) *T { return &v }
