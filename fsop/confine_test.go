package fsop

import (
	"archive/tar"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// opCase is one operation with every path field set to a usable default,
// and a way to point one of the fields elsewhere.
type opCase struct {
	name   string
	fields []string
	build  func(f *fixture, field, p string) OpArgs
}

// pick returns p when field is the one under test, else def.
func pick(field, want, p, def string) string {
	if field == want {
		return p
	}
	return def
}

// opCases covers every operation; stat, ls and cp run with and without
// dereference.
func opCases() []opCase {
	one := func(name string, mk func(p string) OpArgs) opCase {
		return opCase{name, []string{"path"}, func(f *fixture, _, p string) OpArgs { return mk(p) }}
	}
	return []opCase{
		one("ls", func(p string) OpArgs { return &LsRequest{Path: p, Recursive: true} }),
		one("ls-deref", func(p string) OpArgs { return &LsRequest{Path: p, Dereference: true} }),
		one("stat", func(p string) OpArgs { return &StatRequest{Path: p} }),
		one("stat-deref", func(p string) OpArgs { return &StatRequest{Path: p, Dereference: true} }),
		one("head", func(p string) OpArgs { return &HeadRequest{Path: p, Lines: ptr[int64](5)} }),
		one("tail", func(p string) OpArgs { return &TailRequest{Path: p, Bytes: ptr[int64](50)} }),
		one("view", func(p string) OpArgs { return &ViewRequest{Path: p} }),
		one("checksum", func(p string) OpArgs { return &ChecksumRequest{Path: p} }),
		one("file", func(p string) OpArgs { return &FileRequest{Path: p} }),
		one("mkdir", func(p string) OpArgs { return &MkdirRequest{Path: p, Parent: true} }),
		one("rm", func(p string) OpArgs { return &RmRequest{Path: p} }),
		one("chmod", func(p string) OpArgs { return &ChmodRequest{Path: p, Mode: "777"} }),
		one("chown", func(p string) OpArgs { return &ChownRequest{Path: p, Owner: "nobody"} }),
		one("download", func(p string) OpArgs { return &DownloadRequest{Path: p} }),
		one("upload", func(p string) OpArgs { return &UploadRequest{Path: p} }),
		{"mv", []string{"path", "target_path"}, func(f *fixture, field, p string) OpArgs {
			return &MoveRequest{Path: pick(field, "path", p, f.p("a.txt")), TargetPath: pick(field, "target_path", p, f.p("new"))}
		}},
		{"cp", []string{"path", "target_path"}, func(f *fixture, field, p string) OpArgs {
			return &CopyRequest{Path: pick(field, "path", p, f.p("a.txt")), TargetPath: pick(field, "target_path", p, f.p("new"))}
		}},
		{"cp-deref", []string{"path", "target_path"}, func(f *fixture, field, p string) OpArgs {
			return &CopyRequest{Path: pick(field, "path", p, f.p("e")), TargetPath: pick(field, "target_path", p, f.p("new")), Dereference: true}
		}},
		{"symlink", []string{"path", "link_path"}, func(f *fixture, field, p string) OpArgs {
			return &SymlinkRequest{Path: pick(field, "path", p, f.p("a.txt")), LinkPath: pick(field, "link_path", p, f.p("newlink"))}
		}},
		{"compress", []string{"path", "target_path"}, func(f *fixture, field, p string) OpArgs {
			return &CompressRequest{Path: pick(field, "path", p, f.p("e")), TargetPath: pick(field, "target_path", p, f.p("new.tar.gz"))}
		}},
		{"compress-deref", []string{"path", "target_path"}, func(f *fixture, field, p string) OpArgs {
			return &CompressRequest{Path: pick(field, "path", p, f.p("e")), TargetPath: pick(field, "target_path", p, f.p("new.tar.gz")), Dereference: true}
		}},
		{"extract", []string{"path", "target_path"}, func(f *fixture, field, p string) OpArgs {
			return &ExtractRequest{Path: pick(field, "path", p, f.p("arch.tar.gz")), TargetPath: pick(field, "target_path", p, f.p("new"))}
		}},
	}
}

// populate fills the root with the files the default arguments name, and
// symlinks pointing outside the root.
func populate(t *testing.T, f *fixture) {
	f.write("a.txt", "inside\n")
	f.write("d/a.txt", "inside d\n")
	f.write("e/a.txt", "inside e\n")
	arch := makeTarGz(t, []tarEntry{{name: "x/", typ: tar.TypeDir}, {name: "x/y.txt", body: "y"}})
	if err := os.WriteFile(f.local("arch.tar.gz"), arch, 0o644); err != nil {
		t.Fatal(err)
	}
	f.symlink(f.outside, "absdir")                               // absolute link to a directory outside
	f.symlink("../outside", "reldir")                            // relative link to a directory outside
	f.symlink(filepath.Join(f.outside, "secret.txt"), "absfile") // absolute link to a file outside
	f.symlink("../outside/secret.txt", "relfile")                // relative link to a file outside
	f.symlink("d/../../outside/secret.txt", "deepfile")          // leaves through a real directory
	f.symlink("loop2", "loop1")                                  // a loop
	f.symlink("loop1", "loop2")                                  //
	f.symlink("self", "self")                                    // a link to itself
	f.mkdir("deep/er")                                           //
	f.symlink("../../../outside", "deep/er/up")                  // relative link from a subdirectory
	f.symlink(filepath.Join(f.outside, "d"), "d/inner-abs")      // absolute link inside a directory
}

// Paths that pass through something leading out of the root (or through a
// loop) before reaching the last component: every operation must refuse
// them, whichever field they are in.
func throughPaths(f *fixture) map[string]string {
	return map[string]string{
		"dotdot":         facRoot + "/../outside/secret.txt",
		"dotdot-inner":   facRoot + "/d/../../outside/secret.txt",
		"outside-root":   "/etc/passwd",
		"root-sibling":   facRoot + "x/secret.txt",
		"abs-dir-link":   f.p("absdir/secret.txt"),
		"rel-dir-link":   f.p("reldir/secret.txt"),
		"rel-dir-link-d": f.p("reldir/d/a.txt"),
		"nested-abs":     f.p("d/inner-abs/a.txt"),
		"subdir-up":      f.p("deep/er/up/secret.txt"),
		"loop":           f.p("loop1/x"),
		"self-loop":      f.p("self/x"),
	}
}

// Paths whose last component is a link out of the root (or a loop). An
// operation on the link itself (lstat, rm, rename, copy without
// dereference) may succeed; following it must not.
func finalPaths(f *fixture) map[string]string {
	return map[string]string{
		"abs-file-link":  f.p("absfile"),
		"rel-file-link":  f.p("relfile"),
		"deep-file-link": f.p("deepfile"),
		"abs-dir-link":   f.p("absdir"),
		"rel-dir-link":   f.p("reldir"),
		"loop":           f.p("loop1"),
		"self-loop":      f.p("self"),
	}
}

func TestConfinement(t *testing.T) {
	ran := 0
	for _, oc := range opCases() {
		for _, field := range oc.fields {
			for _, set := range []struct {
				name    string
				paths   func(*fixture) map[string]string
				through bool
			}{{"through", throughPaths, true}, {"final", finalPaths, false}} {
				for vec := range set.paths(&fixture{}) {
					name := fmt.Sprintf("%s/%s/%s/%s", oc.name, field, set.name, vec)
					t.Run(name, func(t *testing.T) {
						f := newFixture(t)
						populate(t, f)
						p := set.paths(f)[vec]
						before := f.snapshot()
						res, err := f.runLimits(oc.build(f, field, p), Limits{}, []byte("UPLOADED"))
						f.assertOutsideUnchanged(before)
						if err == nil && carriesOutside(t, res) {
							t.Errorf("result carries data from outside the root: %s", mustJSON(t, res))
						}
						if set.through && err == nil && (oc.name != "symlink" || field != "path") {
							// A link's content is not resolved when it
							// is made, as with ln -s.
							t.Errorf("succeeded: %s", mustJSON(t, res))
						}
						if err != nil && oc.name != "chown" {
							if k := KindOf(err); k == KindFailed {
								t.Errorf("unclassified error: %v", err)
							}
						}
						if set.through && err != nil && oc.name != "chown" {
							want := KindOutsideRoot
							if strings.Contains(vec, "loop") {
								want = KindInvalid
							}
							if k := KindOf(err); k != want {
								t.Errorf("got %v (%v), want %v", k, err, want)
							}
						}
					})
					ran++
				}
			}
		}
	}
	t.Logf("%d confinement cases", ran)
}

// TestConfinementFollowingRefused spells out the final-component cases that
// must fail because the operation follows the link. (ls with dereference
// instead describes a link it cannot follow by the link itself, so that one
// such entry does not fail a whole listing; TestConfinement checks that
// nothing from outside appears.)
func TestConfinementFollowingRefused(t *testing.T) {
	follow := []string{"stat-deref", "head", "tail", "view", "checksum", "download", "chmod", "upload", "cp-deref", "compress-deref", "extract"}
	for _, name := range follow {
		for _, vec := range []string{"abs-file-link", "rel-file-link", "deep-file-link", "loop", "self-loop"} {
			t.Run(name+"/"+vec, func(t *testing.T) {
				f := newFixture(t)
				populate(t, f)
				var oc opCase
				for _, c := range opCases() {
					if c.name == name {
						oc = c
					}
				}
				before := f.snapshot()
				res, err := f.runLimits(oc.build(f, "path", finalPaths(f)[vec]), Limits{}, []byte("UPLOADED"))
				f.assertOutsideUnchanged(before)
				if err == nil {
					t.Fatalf("succeeded: %s", mustJSON(t, res))
				}
				want := KindOutsideRoot
				if strings.Contains(vec, "loop") {
					want = KindInvalid
				}
				if k := KindOf(err); k != want {
					t.Errorf("got %v (%v), want %v", k, err, want)
				}
			})
		}
	}
}
