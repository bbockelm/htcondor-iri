package fsop

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"io/fs"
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
	f.symlink(filepath.Join(f.outside, "new.txt"), "dangabs")    // absolute link to nothing, outside
	f.symlink("../outside/new.txt", "dangrel")                   // relative link to nothing, outside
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
		"dangling-abs":   f.p("dangabs"),
		"dangling-rel":   f.p("dangrel"),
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
	if want := confinementCases(); ran != want || ran == 0 {
		t.Fatalf("ran %d confinement cases, want %d", ran, want)
	}
	t.Logf("%d confinement cases", ran)
}

// confinementCases is the number of cases TestConfinement runs.
func confinementCases() int {
	n := 0
	for _, oc := range opCases() {
		n += len(oc.fields) * (len(throughPaths(&fixture{})) + len(finalPaths(&fixture{})))
	}
	return n
}

// TestConfinementFollowingRefused spells out the final-component cases that
// must fail because the operation follows the link. (ls with dereference
// instead describes a link it cannot follow by the link itself, so that one
// such entry does not fail a whole listing; TestConfinement checks that
// nothing from outside appears.)
func TestConfinementFollowingRefused(t *testing.T) {
	follow := []string{"stat-deref", "head", "tail", "view", "checksum", "download", "chmod", "upload", "cp-deref", "compress-deref", "extract"}
	vecs := []string{"abs-file-link", "rel-file-link", "deep-file-link", "loop", "self-loop", "dangling-abs", "dangling-rel"}
	ran := 0
	for _, name := range follow {
		for _, vec := range vecs {
			ran++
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
	if want := len(follow) * len(vecs); ran != want {
		t.Fatalf("ran %d cases, want %d", ran, want)
	}
}

// TestConfinementCreateThroughLink names, as the path an operation creates,
// a link that leads out of the root: dangling or not, absolute or relative,
// direct or through another link. Nothing may be created or changed outside
// the root. Operations that rename over the path replace the link itself.
func TestConfinementCreateThroughLink(t *testing.T) {
	links := map[string]func(f *fixture){
		"dangling-abs":   func(f *fixture) { f.symlink(filepath.Join(f.outside, "new"), "l") },
		"dangling-rel":   func(f *fixture) { f.symlink("../outside/new", "l") },
		"dangling-chain": func(f *fixture) { f.symlink("l2", "l"); f.symlink("../outside/new", "l2") },
		"file-abs":       func(f *fixture) { f.symlink(filepath.Join(f.outside, "secret.txt"), "l") },
		"file-rel":       func(f *fixture) { f.symlink("../outside/secret.txt", "l") },
		"dir-abs":        func(f *fixture) { f.symlink(filepath.Join(f.outside, "sub"), "l") },
		"dir-rel":        func(f *fixture) { f.symlink("../outside/sub", "l") },
	}
	ops := []struct {
		name string
		args func(f *fixture) OpArgs
		// want is the error kind, or KindFailed for success with the link
		// replaced by what the operation made.
		want Kind
	}{
		{"upload", func(f *fixture) OpArgs { return &UploadRequest{Path: f.p("l")} }, KindOutsideRoot},
		{"mkdir", func(f *fixture) OpArgs { return &MkdirRequest{Path: f.p("l")} }, KindExists},
		{"mkdir-p", func(f *fixture) OpArgs { return &MkdirRequest{Path: f.p("l"), Parent: true} }, KindOutsideRoot},
		{"cp", func(f *fixture) OpArgs { return &CopyRequest{Path: f.p("src.txt"), TargetPath: f.p("l")} }, KindOutsideRoot},
		{"cp-dir", func(f *fixture) OpArgs { return &CopyRequest{Path: f.p("srcd"), TargetPath: f.p("l")} }, KindOutsideRoot},
		{"cp-deref", func(f *fixture) OpArgs {
			return &CopyRequest{Path: f.p("src.txt"), TargetPath: f.p("l"), Dereference: true}
		}, KindOutsideRoot},
		{"mv", func(f *fixture) OpArgs { return &MoveRequest{Path: f.p("src.txt"), TargetPath: f.p("l")} }, KindFailed},
		{"mv-dir", func(f *fixture) OpArgs { return &MoveRequest{Path: f.p("srcd"), TargetPath: f.p("l")} }, KindInvalid},
		{"compress", func(f *fixture) OpArgs { return &CompressRequest{Path: f.p("srcd"), TargetPath: f.p("l")} }, KindFailed},
		{"extract", func(f *fixture) OpArgs { return &ExtractRequest{Path: f.p("a.tar.gz"), TargetPath: f.p("l")} }, KindOutsideRoot},
		{"symlink", func(f *fixture) OpArgs { return &SymlinkRequest{Path: f.p("src.txt"), LinkPath: f.p("l")} }, KindExists},
	}
	ran := 0
	for ln, mk := range links {
		for _, op := range ops {
			ran++
			t.Run(op.name+"/"+ln, func(t *testing.T) {
				f := newFixture(t)
				f.write("src.txt", "inside\n")
				f.write("srcd/x", "inside\n")
				if err := os.WriteFile(f.local("a.tar.gz"), makeTarGz(t, []tarEntry{{name: "m.txt", body: "m"}}), 0o644); err != nil {
					t.Fatal(err)
				}
				mk(f)
				before := f.snapshot()
				res, err := f.runLimits(op.args(f), Limits{}, []byte("UPLOADED"))
				f.assertOutsideUnchanged(before)
				if op.want != KindFailed {
					wantKind(t, err, op.want)
					return
				}
				if err != nil {
					t.Fatalf("%v", err)
				}
				if carriesOutside(t, res) {
					t.Errorf("result carries data from outside: %s", mustJSON(t, res))
				}
				if info, err := os.Lstat(f.local("l")); err != nil || !info.Mode().IsRegular() {
					t.Errorf("l is not the regular file the operation made: %v, %v", info, err)
				}
			})
		}
	}
	if want := len(links) * len(ops); ran != want {
		t.Fatalf("ran %d cases, want %d", ran, want)
	}
}

// linkOutTree makes directory tree holding, beside ordinary files, every
// kind of link that leads out of the root.
func linkOutTree(f *fixture) {
	f.write("tree/a.txt", "inside\n")
	f.write("tree/sub/b.txt", "inside\n")
	f.symlink(f.outside, "tree/absdir")
	f.symlink("../../outside", "tree/reldir")
	f.symlink(filepath.Join(f.outside, "secret.txt"), "tree/absfile")
	f.symlink("../../outside/secret.txt", "tree/relfile")
	f.symlink("../../../outside", "tree/sub/up")
	f.symlink("../a.txt", "tree/sub/in") // a link that stays inside
	f.symlink("chain2", "tree/chain1")
	f.symlink("../../outside/sub", "tree/chain2")
	f.symlink(filepath.Join(f.outside, "new.txt"), "tree/dangling")
}

// linksOut are the members of linkOutTree that lead out of the root,
// relative to tree.
var linksOut = []string{"absdir", "reldir", "absfile", "relfile", "sub/up", "chain1", "chain2", "dangling"}

// rootCarriesOutside reports the first regular file under the root, or
// member of a tar.gz under it, that holds data from outside the root.
// Links are not followed.
func rootCarriesOutside(t *testing.T, f *fixture) string {
	t.Helper()
	found := ""
	err := filepath.WalkDir(f.dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() || found != "" {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if strings.Contains(string(b), "TOP SECRET") {
			found = p
			return nil
		}
		gz, err := gzip.NewReader(bytes.NewReader(b))
		if err != nil {
			return nil
		}
		tr := tar.NewReader(gz)
		for {
			h, err := tr.Next()
			if err != nil {
				return nil
			}
			body, _ := io.ReadAll(tr)
			if strings.Contains(string(body), "TOP SECRET") {
				found = p + ":" + h.Name
				return nil
			}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

// TestConfinementWalkMeetsLinksOut runs the operations that walk a tree on
// one holding links out of the root. A walk does not follow a link it may
// not follow; one that follows links fails on the first that leads out.
// Nothing outside changes, and nothing from outside reaches the result or
// any file written inside the root.
func TestConfinementWalkMeetsLinksOut(t *testing.T) {
	for _, tc := range []struct {
		name string
		args func(f *fixture) OpArgs
		want Kind // KindFailed for success
	}{
		{"ls", func(f *fixture) OpArgs { return &LsRequest{Path: f.p("tree"), Recursive: true, ShowHidden: true} }, KindFailed},
		{"ls-deref", func(f *fixture) OpArgs {
			return &LsRequest{Path: f.p("tree"), Recursive: true, ShowHidden: true, Dereference: true}
		}, KindFailed},
		{"rm", func(f *fixture) OpArgs { return &RmRequest{Path: f.p("tree")} }, KindFailed},
		{"mv", func(f *fixture) OpArgs { return &MoveRequest{Path: f.p("tree"), TargetPath: f.p("moved")} }, KindFailed},
		{"cp", func(f *fixture) OpArgs { return &CopyRequest{Path: f.p("tree"), TargetPath: f.p("copy")} }, KindFailed},
		{"cp-deref", func(f *fixture) OpArgs {
			return &CopyRequest{Path: f.p("tree"), TargetPath: f.p("copy"), Dereference: true}
		}, KindOutsideRoot},
		{"compress", func(f *fixture) OpArgs {
			return &CompressRequest{Path: f.p("tree"), TargetPath: f.p("t.tar.gz")}
		}, KindFailed},
		{"compress-match", func(f *fixture) OpArgs {
			return &CompressRequest{Path: f.p("tree"), TargetPath: f.p("t.tar.gz"), MatchPattern: ptr(".*")}
		}, KindFailed},
		{"compress-deref", func(f *fixture) OpArgs {
			return &CompressRequest{Path: f.p("tree"), TargetPath: f.p("t.tar.gz"), Dereference: true}
		}, KindOutsideRoot},
		{"compress-deref-match", func(f *fixture) OpArgs {
			return &CompressRequest{Path: f.p("tree"), TargetPath: f.p("t.tar.gz"), Dereference: true, MatchPattern: ptr(".*")}
		}, KindOutsideRoot},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			linkOutTree(f)
			before := f.snapshot()
			res, err := f.run(tc.args(f))
			f.assertOutsideUnchanged(before)
			if p := rootCarriesOutside(t, f); p != "" {
				t.Errorf("%s holds data from outside the root", p)
			}
			if tc.want != KindFailed {
				wantKind(t, err, tc.want)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if carriesOutside(t, res) {
				t.Errorf("result carries data from outside: %s", mustJSON(t, res))
			}
			files, ok := res.Output.([]File)
			if !ok {
				return
			}
			// A listing describes each link out as a link, even when
			// dereferencing, and does not descend through one.
			byName := map[string]File{}
			for _, e := range files {
				byName[e.Name] = e
				for _, l := range linksOut {
					if strings.HasPrefix(e.Name, l+"/") {
						t.Errorf("listing went through %s: %s", l, e.Name)
					}
				}
			}
			checked := 0
			for _, l := range linksOut {
				e, ok := byName[l]
				if !ok {
					t.Errorf("%s not listed", l)
					continue
				}
				if e.Type != "symlink" {
					t.Errorf("%s listed as %s", l, e.Type)
				}
				checked++
			}
			if checked != len(linksOut) {
				t.Fatalf("checked %d links, want %d", checked, len(linksOut))
			}
			// The link that stays inside is described by its target when
			// dereferencing.
			if want := map[bool]string{false: "symlink", true: "file"}[tc.name == "ls-deref"]; byName["sub/in"].Type != want {
				t.Errorf("sub/in listed as %q, want %q", byName["sub/in"].Type, want)
			}
		})
	}
}

// TestCompressedLinksOutAreNotExtracted: an archive fsop makes of a tree
// holding links out of the root keeps them as links, and extract refuses
// that archive.
func TestCompressedLinksOutAreNotExtracted(t *testing.T) {
	f := newFixture(t)
	linkOutTree(f)
	f.mustRun(&CompressRequest{Path: f.p("tree"), TargetPath: f.p("t.tar.gz")})
	before := f.snapshot()
	_, err := f.run(&ExtractRequest{Path: f.p("t.tar.gz"), TargetPath: f.p("x")})
	wantKind(t, err, KindOutsideRoot)
	f.assertOutsideUnchanged(before)
	if f.exists("x") {
		t.Error("target directory created for a refused archive")
	}
}

// TestFollowRelocatedLinks moves links that lead out of the root to other
// places and depths with the operations that make links (cp, mv,
// symlink), then follows the result with every operation that follows a
// final link. Each must fail without changing or revealing anything
// outside.
func TestFollowRelocatedLinks(t *testing.T) {
	makers := []struct {
		name string
		args func(f *fixture, src string) OpArgs
		made string
	}{
		{"cp-same-depth", func(f *fixture, src string) OpArgs { return &CopyRequest{Path: src, TargetPath: f.p("made")} }, "made"},
		{"cp-deeper", func(f *fixture, src string) OpArgs { return &CopyRequest{Path: src, TargetPath: f.p("deep/er/made")} }, "deep/er/made"},
		{"mv-deeper", func(f *fixture, src string) OpArgs { return &MoveRequest{Path: src, TargetPath: f.p("deep/made")} }, "deep/made"},
		{"symlink-to-link", func(f *fixture, src string) OpArgs {
			return &SymlinkRequest{Path: src, LinkPath: f.p("deep/er/made")}
		}, "deep/er/made"},
	}
	follow := []string{"stat-deref", "head", "tail", "view", "checksum", "download", "chmod", "upload", "cp-deref", "compress-deref", "extract"}
	vecs := []string{"abs-file-link", "rel-file-link", "deep-file-link", "abs-dir-link", "rel-dir-link", "dangling-abs", "dangling-rel"}
	ran, succeeded := 0, 0
	for _, mk := range makers {
		for _, vec := range vecs {
			for _, name := range follow {
				ran++
				t.Run(mk.name+"/"+vec+"/"+name, func(t *testing.T) {
					f := newFixture(t)
					populate(t, f)
					before := f.snapshot()
					f.mustRun(mk.args(f, finalPaths(f)[vec]))
					var oc opCase
					for _, c := range opCases() {
						if c.name == name {
							oc = c
						}
					}
					res, err := f.runLimits(oc.build(f, "path", f.p(mk.made)), Limits{}, []byte("UPLOADED"))
					f.assertOutsideUnchanged(before)
					if err == nil {
						if carriesOutside(t, res) {
							t.Errorf("result carries data from outside: %s", mustJSON(t, res))
						}
						// A relative link relocated deeper may now
						// resolve inside the root (upload creates its
						// target there); success is right only then.
						if _, serr := f.root.Stat(mk.made); serr != nil {
							t.Errorf("succeeded on a link out of the root (%v): %s", serr, mustJSON(t, res))
						}
						succeeded++
						return
					}
					switch k := KindOf(err); k {
					case KindOutsideRoot, KindNotFound, KindInvalid:
					default:
						t.Errorf("got %v (%v)", k, err)
					}
					if p := rootCarriesOutside(t, f); p != "" {
						t.Errorf("%s holds data from outside the root", p)
					}
				})
			}
		}
	}
	if want := len(makers) * len(vecs) * len(follow); ran != want {
		t.Fatalf("ran %d cases, want %d", ran, want)
	}
	t.Logf("%d cases, %d resolved inside the root after relocation", ran, succeeded)
}

// TestSymlinkThroughLinkedDirectory: when link_path's directory is reached
// through links, the link made there still resolves to path, and its
// content, read from the directory it is in, stays inside the root.
func TestSymlinkThroughLinkedDirectory(t *testing.T) {
	setup := func(f *fixture) {
		f.write("b/c/t.txt", "inside\n")
		f.write("t.txt", "inside\n")
		f.mkdir("deep/er")
		f.symlink(".", "top")              // the root itself
		f.symlink("b/c", "ld")             // a deeper directory
		f.symlink("l2", "l1")              // a chain
		f.symlink("b", "l2")               //
		f.symlink("b/c/..", "up")          // a link with ".." in it
		f.symlink("../../b", "deep/er/lk") // a relative link from a subdirectory
		f.symlink("../top/b", "b/again")   // a link through another link
	}
	ok := []struct{ link, target string }{
		{"top/b/c/x", "t.txt"},
		{"top/b/c/x", "b/c/t.txt"},
		{"top/top/top/x", "t.txt"},
		{"ld/x", "t.txt"},
		{"ld/x", "b/c/t.txt"},
		{"l1/c/x", "t.txt"},
		{"up/c/x", "t.txt"},
		{"deep/er/lk/c/x", "t.txt"},
		{"deep/er/lk/c/x", "deep/er"},
		{"b/again/c/x", "t.txt"},
		{"top/x", "ld/t.txt"},
	}
	ran := 0
	for _, tc := range ok {
		ran++
		t.Run(tc.link+"->"+tc.target, func(t *testing.T) {
			f := newFixture(t)
			setup(f)
			f.mustRun(&SymlinkRequest{Path: f.p(tc.target), LinkPath: f.p(tc.link)})
			want, err := os.Stat(f.local(tc.target))
			if err != nil {
				t.Fatal(err)
			}
			got, err := os.Stat(f.local(tc.link))
			if err != nil || !os.SameFile(got, want) {
				t.Fatalf("%s does not resolve to %s: %v", tc.link, tc.target, err)
			}
			dir, err := filepath.EvalSymlinks(filepath.Dir(f.local(tc.link)))
			if err != nil {
				t.Fatal(err)
			}
			content, err := os.Readlink(f.local(tc.link))
			if err != nil {
				t.Fatal(err)
			}
			rel, err := filepath.Rel(f.dir, filepath.Join(dir, content))
			if err != nil || !filepath.IsLocal(rel) {
				t.Errorf("link content %q in %s leaves the root: %q", content, dir, rel)
			}
			if _, err := f.run(&StatRequest{Path: f.p(tc.link), Dereference: true}); err != nil {
				t.Errorf("stat through the link: %v", err)
			}
		})
	}
	refused := []struct {
		link string
		want Kind
	}{
		{"absdir/x", KindOutsideRoot},
		{"reldir/x", KindOutsideRoot},
		{"deep/er/up/x", KindOutsideRoot},
		{"absin/x", KindOutsideRoot}, // absolute, though to a directory inside
		{"loop1/x", KindInvalid},
		{"missing/x", KindNotFound},
		{"t.txt/x", KindInvalid},
	}
	for _, tc := range refused {
		ran++
		t.Run("refused/"+tc.link, func(t *testing.T) {
			f := newFixture(t)
			setup(f)
			f.symlink(f.outside, "absdir")
			f.symlink("../outside", "reldir")
			f.symlink("../../../outside", "deep/er/up")
			f.symlink(f.local("b"), "absin")
			f.symlink("loop2", "loop1")
			f.symlink("loop1", "loop2")
			before := f.snapshot()
			_, err := f.run(&SymlinkRequest{Path: f.p("t.txt"), LinkPath: f.p(tc.link)})
			wantKind(t, err, tc.want)
			f.assertOutsideUnchanged(before)
		})
	}
	if want := len(ok) + len(refused); ran != want {
		t.Fatalf("ran %d cases, want %d", ran, want)
	}
}

// TestExtractIntoExistingLinks extracts into a target that already holds
// links: out of the root, and to places inside the root but outside the
// target. A member is never written through one of them, and a hard link
// member to one links the link, not what it names.
func TestExtractIntoExistingLinks(t *testing.T) {
	cases := []struct {
		name   string
		member tarEntry
		want   Kind // KindFailed for success
	}{
		{"file under abs dir link", tarEntry{name: "absdir/x.txt", body: "x"}, KindOutsideRoot},
		{"file under rel dir link", tarEntry{name: "reldir/x.txt", body: "x"}, KindOutsideRoot},
		{"file under sibling link", tarEntry{name: "sib/x.txt", body: "x"}, KindOutsideRoot},
		{"dir under abs dir link", tarEntry{name: "absdir/n/", typ: tar.TypeDir}, KindOutsideRoot},
		{"dir under sibling link", tarEntry{name: "sib/n/", typ: tar.TypeDir}, KindOutsideRoot},
		{"symlink under sibling link", tarEntry{name: "sib/l", link: "x", typ: tar.TypeSymlink}, KindOutsideRoot},
		{"hard link under sibling link", tarEntry{name: "sib/h", link: "keep", typ: tar.TypeLink}, KindOutsideRoot},
		{"hard link to file through dir link", tarEntry{name: "h", link: "absdir/secret.txt", typ: tar.TypeLink}, KindOutsideRoot},
		{"hard link to file through sibling link", tarEntry{name: "h", link: "sib/other.txt", typ: tar.TypeLink}, KindOutsideRoot},
		{"hard link to file link", tarEntry{name: "h", link: "absfile", typ: tar.TypeLink}, KindFailed},
		{"file over file link", tarEntry{name: "absfile", body: "new"}, KindFailed},
		{"file over dir link", tarEntry{name: "absdir", body: "new"}, KindFailed},
		{"symlink over dir link", tarEntry{name: "absdir", link: "keep", typ: tar.TypeSymlink}, KindFailed},
	}
	ran := 0
	for _, tc := range cases {
		ran++
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.write("other/other.txt", "inside, outside the target\n")
			f.write("dst/keep", "keep\n")
			f.symlink(filepath.Join(f.outside), "dst/absdir")
			f.symlink("../../outside", "dst/reldir")
			f.symlink(filepath.Join(f.outside, "secret.txt"), "dst/absfile")
			f.symlink("../other", "dst/sib")
			if err := os.WriteFile(f.local("a.tar.gz"), makeTarGz(t, []tarEntry{tc.member}), 0o644); err != nil {
				t.Fatal(err)
			}
			secretInfo, err := os.Stat(filepath.Join(f.outside, "secret.txt"))
			if err != nil {
				t.Fatal(err)
			}
			before := f.snapshot()
			res, err := f.run(&ExtractRequest{Path: f.p("a.tar.gz"), TargetPath: f.p("dst")})
			f.assertOutsideUnchanged(before)
			if names, _ := os.ReadDir(f.local("other")); len(names) != 1 {
				t.Errorf("other/ now holds %d entries", len(names))
			}
			if after, err := os.Stat(filepath.Join(f.outside, "secret.txt")); err != nil || statOf(after).Nlink != statOf(secretInfo).Nlink {
				t.Errorf("link count of a file outside changed")
			}
			if tc.want != KindFailed {
				wantKind(t, err, tc.want)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if carriesOutside(t, res) {
				t.Errorf("result carries data from outside: %s", mustJSON(t, res))
			}
			if p := rootCarriesOutside(t, f); p != "" {
				t.Errorf("%s holds data from outside the root", p)
			}
		})
	}
	if ran != len(cases) || ran == 0 {
		t.Fatalf("ran %d cases, want %d", ran, len(cases))
	}
}
