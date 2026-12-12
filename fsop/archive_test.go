package fsop

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"slices"
	"testing"
)

// members lists the names in the tar.gz at local path p.
func members(t *testing.T, p string) []string {
	t.Helper()
	fh, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()
	gz, err := gzip.NewReader(fh)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	var n []string
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return n
		}
		if err != nil {
			t.Fatal(err)
		}
		n = append(n, h.Name)
	}
}

func TestCompressExtract(t *testing.T) {
	f := newFixture(t)
	f.write("src/a.txt", "A")
	f.write("src/sub/b.dat", "B")
	f.write("src/sub/c.txt", "C")
	f.symlink("a.txt", "src/la")
	if err := os.Chmod(f.local("src/sub/b.dat"), 0o600); err != nil {
		t.Fatal(err)
	}

	got := f.mustRun(&CompressRequest{Path: f.p("src"), TargetPath: f.p("out.tar.gz")}).Output.(File)
	if got.Name != "out.tar.gz" || got.Type != "file" {
		t.Errorf("compress = %+v", got)
	}
	want := []string{"src/", "src/a.txt", "src/la", "src/sub/", "src/sub/b.dat", "src/sub/c.txt"}
	if m := members(t, f.local("out.tar.gz")); !slices.Equal(m, want) {
		t.Errorf("members = %v, want %v", m, want)
	}

	got = f.mustRun(&ExtractRequest{Path: f.p("out.tar.gz"), TargetPath: f.p("x"), Compression: GzipCompression}).Output.(File)
	if got.Name != "x" || got.Type != "directory" {
		t.Errorf("extract = %+v", got)
	}
	if f.read("x/src/a.txt") != "A" || f.read("x/src/sub/b.dat") != "B" {
		t.Error("extracted content differs")
	}
	if l, err := os.Readlink(f.local("x/src/la")); err != nil || l != "a.txt" {
		t.Errorf("extracted link = %q, %v", l, err)
	}
	if info, _ := os.Stat(f.local("x/src/sub/b.dat")); info.Mode().Perm() != 0o600 {
		t.Errorf("extracted mode = %v", info.Mode())
	}

	// match_pattern keeps regular files whose ./-relative path matches.
	f.mustRun(&CompressRequest{Path: f.p("src"), TargetPath: f.p("txt.tar.gz"), MatchPattern: ptr(`.*\.txt`)})
	if m, want := members(t, f.local("txt.tar.gz")), []string{"src/a.txt", "src/sub/c.txt"}; !slices.Equal(m, want) {
		t.Errorf("pattern members = %v, want %v", m, want)
	}
	f.mustRun(&CompressRequest{Path: f.p("src"), TargetPath: f.p("top.tar.gz"), MatchPattern: ptr(`\./[a-z]\.txt`)})
	if m, want := members(t, f.local("top.tar.gz")), []string{"src/a.txt"}; !slices.Equal(m, want) {
		t.Errorf("anchored pattern members = %v, want %v", m, want)
	}

	// The archive does not contain itself.
	f.mustRun(&CompressRequest{Path: f.p("src"), TargetPath: f.p("src/self.tar.gz")})
	for _, m := range members(t, f.local("src/self.tar.gz")) {
		if m == "src/self.tar.gz" || len(m) > 15 && m[:15] == "src/.self.tar.g" {
			t.Errorf("archive contains itself: %s", m)
		}
	}

	// A single file, dereferencing a link.
	f.mustRun(&CompressRequest{Path: f.p("src/la"), TargetPath: f.p("one.tar.gz"), Dereference: true})
	if m := members(t, f.local("one.tar.gz")); !slices.Equal(m, []string{"la"}) {
		t.Errorf("single-file members = %v", m)
	}

	for _, c := range []string{NoCompression, "urn:doe-iri:compression:bzip2"} {
		_, err := f.run(&CompressRequest{Path: f.p("src"), TargetPath: f.p("n.tar"), Compression: c})
		wantKind(t, err, KindNotSupported)
		_, err = f.run(&ExtractRequest{Path: f.p("out.tar.gz"), TargetPath: f.p("y"), Compression: c})
		wantKind(t, err, KindNotSupported)
	}
	_, err := f.run(&CompressRequest{Path: f.p("src"), TargetPath: f.p("bad.tar.gz"), MatchPattern: ptr("(")})
	wantKind(t, err, KindInvalid)
	_, err = f.run(&ExtractRequest{Path: f.p("src/a.txt"), TargetPath: f.p("y")})
	wantKind(t, err, KindInvalid)
}

// tarEntry describes one member of a crafted archive.
type tarEntry struct {
	name, link, body string
	typ              byte
}

func makeTarGz(t *testing.T, entries []tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		typ := e.typ
		if typ == 0 {
			typ = tar.TypeReg
		}
		h := &tar.Header{Name: e.name, Linkname: e.link, Typeflag: typ, Mode: 0o644, Size: int64(len(e.body)), Format: tar.FormatPAX}
		if typ != tar.TypeReg {
			h.Size = 0
		}
		if typ == tar.TypeDir {
			h.Mode = 0o755
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Size > 0 {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestExtractRefusesMembers(t *testing.T) {
	ok := tarEntry{name: "fine.txt", body: "fine"}
	for _, tc := range []struct {
		name  string
		entry tarEntry
		kind  Kind
	}{
		{"dotdot", tarEntry{name: "../escaped.txt", body: "x"}, KindOutsideRoot},
		{"nested dotdot", tarEntry{name: "a/../../escaped.txt", body: "x"}, KindOutsideRoot},
		{"dotdot at end", tarEntry{name: "a/..", typ: tar.TypeDir}, KindOutsideRoot},
		{"absolute", tarEntry{name: "/tmp/escaped.txt", body: "x"}, KindOutsideRoot},
		{"symlink absolute", tarEntry{name: "l", link: "/etc", typ: tar.TypeSymlink}, KindOutsideRoot},
		{"symlink out", tarEntry{name: "l", link: "../../outside", typ: tar.TypeSymlink}, KindOutsideRoot},
		{"symlink out from subdir", tarEntry{name: "a/b/l", link: "../../..", typ: tar.TypeSymlink}, KindOutsideRoot},
		{"symlink empty", tarEntry{name: "l", typ: tar.TypeSymlink}, KindInvalid},
		{"hardlink out", tarEntry{name: "h", link: "../outside/secret.txt", typ: tar.TypeLink}, KindOutsideRoot},
		{"hardlink absolute", tarEntry{name: "h", link: "/etc/passwd", typ: tar.TypeLink}, KindOutsideRoot},
		{"char device", tarEntry{name: "null", typ: tar.TypeChar}, KindInvalid},
		{"block device", tarEntry{name: "sda", typ: tar.TypeBlock}, KindInvalid},
		{"fifo", tarEntry{name: "p", typ: tar.TypeFifo}, KindInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			// The refused member comes after a good one: nothing at all
			// may be written.
			if err := os.WriteFile(f.local("a.tar.gz"), makeTarGz(t, []tarEntry{ok, tc.entry}), 0o644); err != nil {
				t.Fatal(err)
			}
			before := f.snapshot()
			_, err := f.run(&ExtractRequest{Path: f.p("a.tar.gz"), TargetPath: f.p("dst/inner")})
			wantKind(t, err, tc.kind)
			if f.exists("dst") {
				t.Error("target directory created for a refused archive")
			}
			f.assertOutsideUnchanged(before)
			if _, err := os.Lstat(f.base + "/escaped.txt"); err == nil {
				t.Error("escaped.txt written")
			}
		})
	}
}

// TestExtractLinkChain: each link is lexically inside the target directory,
// but together they lead out of it. The writes go through a root opened on
// the target, which refuses the resolution.
func TestExtractLinkChain(t *testing.T) {
	f := newFixture(t)
	arch := makeTarGz(t, []tarEntry{
		{name: "b", link: ".", typ: tar.TypeSymlink},
		{name: "a", link: "b/..", typ: tar.TypeSymlink},
		{name: "a/escaped.txt", body: "x"},
	})
	if err := os.WriteFile(f.local("a.tar.gz"), arch, 0o644); err != nil {
		t.Fatal(err)
	}
	f.mkdir("dst")
	_, err := f.run(&ExtractRequest{Path: f.p("a.tar.gz"), TargetPath: f.p("dst")})
	wantKind(t, err, KindOutsideRoot)
	if f.exists("escaped.txt") {
		t.Error("escaped.txt written beside the target directory")
	}
}

func TestExtractReplacesLinkRatherThanWritingThrough(t *testing.T) {
	f := newFixture(t)
	f.write("dst/keep", "keep")
	f.symlink("keep", "dst/f")
	if err := os.WriteFile(f.local("a.tar.gz"), makeTarGz(t, []tarEntry{{name: "f", body: "new"}}), 0o644); err != nil {
		t.Fatal(err)
	}
	f.mustRun(&ExtractRequest{Path: f.p("a.tar.gz"), TargetPath: f.p("dst")})
	if f.read("dst/keep") != "keep" || f.read("dst/f") != "new" {
		t.Errorf("keep=%q f=%q", f.read("dst/keep"), f.read("dst/f"))
	}
	if info, _ := os.Lstat(f.local("dst/f")); !info.Mode().IsRegular() {
		t.Error("dst/f is still a link")
	}
}

func TestExtractHardLink(t *testing.T) {
	f := newFixture(t)
	arch := makeTarGz(t, []tarEntry{
		{name: "d/", typ: tar.TypeDir},
		{name: "d/orig", body: "O"},
		{name: "d/hard", link: "d/orig", typ: tar.TypeLink},
	})
	if err := os.WriteFile(f.local("a.tar.gz"), arch, 0o644); err != nil {
		t.Fatal(err)
	}
	f.mustRun(&ExtractRequest{Path: f.p("a.tar.gz"), TargetPath: f.p("x")})
	a, _ := os.Stat(f.local("x/d/orig"))
	b, _ := os.Stat(f.local("x/d/hard"))
	if a == nil || b == nil || !os.SameFile(a, b) {
		t.Error("hard link not extracted as a link")
	}
}
