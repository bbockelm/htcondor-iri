package fsop

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"slices"
	"strconv"
	"syscall"
	"testing"
)

func names(t *testing.T, res Result) []string {
	t.Helper()
	files, ok := res.Output.([]File)
	if !ok {
		t.Fatalf("output is %T, want []File", res.Output)
	}
	var n []string
	for _, f := range files {
		n = append(n, f.Name)
	}
	return n
}

func TestLs(t *testing.T) {
	f := newFixture(t)
	f.write("a.txt", "hello\n")
	f.write(".hidden", "h")
	f.write("sub/b.txt", "b")
	f.write("sub/.c", "c")
	f.symlink("a.txt", "link")
	f.symlink("sub", "sublink")

	if got, want := names(t, f.mustRun(&LsRequest{Path: f.p(".")})), []string{"a.txt", "link", "sub", "sublink"}; !slices.Equal(got, want) {
		t.Errorf("ls = %v, want %v", got, want)
	}
	if got, want := names(t, f.mustRun(&LsRequest{Path: f.p(".") + "/", ShowHidden: true})), []string{".hidden", "a.txt", "link", "sub", "sublink"}; !slices.Equal(got, want) {
		t.Errorf("ls -a = %v, want %v", got, want)
	}
	if got, want := names(t, f.mustRun(&LsRequest{Path: f.p("."), Recursive: true})), []string{"a.txt", "link", "sub", "sub/b.txt", "sublink"}; !slices.Equal(got, want) {
		t.Errorf("ls -R = %v, want %v", got, want)
	}
	if got, want := names(t, f.mustRun(&LsRequest{Path: f.p("sublink")})), []string{"b.txt"}; !slices.Equal(got, want) {
		t.Errorf("ls of a link to a directory = %v, want %v", got, want)
	}

	files := f.mustRun(&LsRequest{Path: f.p("a.txt")}).Output.([]File)
	if len(files) != 1 {
		t.Fatalf("ls of a file: %v", files)
	}
	a := files[0]
	if a.Name != "a.txt" || a.Type != "file" || a.Size != "6" || a.Permissions != "rw-r--r--" || a.LinkTarget != nil {
		t.Errorf("a.txt entry = %+v", a)
	}
	if _, err := strconv.Atoi(a.User); err == nil {
		t.Logf("user name did not resolve (%s); numeric fallback", a.User)
	}

	l := f.mustRun(&LsRequest{Path: f.p("link")}).Output.([]File)[0]
	if l.Type != "symlink" || l.LinkTarget == nil || *l.LinkTarget != "a.txt" {
		t.Errorf("link entry = %+v", l)
	}
	l = f.mustRun(&LsRequest{Path: f.p("link"), Dereference: true}).Output.([]File)[0]
	if l.Type != "file" || l.LinkTarget != nil || l.Size != "6" {
		t.Errorf("dereferenced link entry = %+v", l)
	}
	n := f.mustRun(&LsRequest{Path: f.p("a.txt"), NumericUID: true}).Output.([]File)[0]
	if n.User != strconv.Itoa(os.Getuid()) || n.Group != strconv.Itoa(os.Getgid()) {
		t.Errorf("numeric ids = %s:%s, want %d:%d", n.User, n.Group, os.Getuid(), os.Getgid())
	}

	_, err := f.runLimits(&LsRequest{Path: f.p(".")}, Limits{LsEntries: 2}, nil)
	wantKind(t, err, KindTooLarge)
	_, err = f.run(&LsRequest{Path: f.p("missing")})
	wantKind(t, err, KindNotFound)
}

func TestStat(t *testing.T) {
	f := newFixture(t)
	f.write("a.txt", "hello\n")
	f.symlink("a.txt", "link")
	st := f.mustRun(&StatRequest{Path: f.p("a.txt")}).Output.(FileStat)
	if st.Size != 6 || st.Mode&syscall.S_IFMT != syscall.S_IFREG || st.Mode&0o777 != 0o644 || st.UID != int64(os.Getuid()) || st.Nlink != 1 || st.Ino == 0 || st.Mtime == 0 {
		t.Errorf("stat = %+v", st)
	}
	ls := f.mustRun(&StatRequest{Path: f.p("link")}).Output.(FileStat)
	if ls.Mode&syscall.S_IFMT != syscall.S_IFLNK {
		t.Errorf("stat of link mode = %o", ls.Mode)
	}
	ds := f.mustRun(&StatRequest{Path: f.p("link"), Dereference: true}).Output.(FileStat)
	if ds.Ino != st.Ino {
		t.Errorf("dereferenced stat ino %d, want %d", ds.Ino, st.Ino)
	}
}

func content(t *testing.T, res Result) FileContent {
	t.Helper()
	c, ok := res.Output.(FileContent)
	if !ok {
		t.Fatalf("output is %T", res.Output)
	}
	return c
}

func TestHeadTailView(t *testing.T) {
	f := newFixture(t)
	const text = "one\ntwo\nthree\nfour\n"
	f.write("f", text)
	f.write("nonl", "a\nb")
	f.write("empty", "")
	for _, tc := range []struct {
		name       string
		args       OpArgs
		want       string
		unit       ContentUnit
		start, end int64
	}{
		{"head lines", &HeadRequest{Path: f.p("f"), Lines: ptr[int64](2)}, "one\ntwo\n", UnitLines, 0, 2},
		{"head lines past end", &HeadRequest{Path: f.p("f"), Lines: ptr[int64](10)}, text, UnitLines, 0, 4},
		{"head zero lines", &HeadRequest{Path: f.p("f"), Lines: ptr[int64](0)}, "", UnitLines, 0, 0},
		{"head bytes", &HeadRequest{Path: f.p("f"), Bytes: ptr[int64](5)}, "one\nt", UnitBytes, 0, 5},
		{"head skip trailing lines", &HeadRequest{Path: f.p("f"), Lines: ptr[int64](1), SkipTrailing: true}, "one\ntwo\nthree\n", UnitLines, 0, 3},
		{"head skip trailing bytes", &HeadRequest{Path: f.p("f"), Bytes: ptr[int64](5), SkipTrailing: true}, "one\ntwo\nthree\n", UnitBytes, 0, 14},
		{"head skip more than all", &HeadRequest{Path: f.p("f"), Lines: ptr[int64](9), SkipTrailing: true}, "", UnitLines, 0, 0},
		{"head no final newline", &HeadRequest{Path: f.p("nonl"), Lines: ptr[int64](5)}, "a\nb", UnitLines, 0, 2},
		{"head empty file", &HeadRequest{Path: f.p("empty"), Lines: ptr[int64](5)}, "", UnitLines, 0, 0},
		{"tail lines", &TailRequest{Path: f.p("f"), Lines: ptr[int64](2)}, "three\nfour\n", UnitLines, 2, 4},
		{"tail skip heading lines", &TailRequest{Path: f.p("f"), Lines: ptr[int64](1), SkipHeading: true}, "two\nthree\nfour\n", UnitLines, 1, 4},
		{"tail bytes", &TailRequest{Path: f.p("f"), Bytes: ptr[int64](5)}, "four\n", UnitBytes, 14, 19},
		{"tail skip heading bytes", &TailRequest{Path: f.p("f"), Bytes: ptr[int64](4), SkipHeading: true}, "two\nthree\nfour\n", UnitBytes, 4, 19},
		{"tail more than all", &TailRequest{Path: f.p("f"), Lines: ptr[int64](40)}, text, UnitLines, 0, 4},
		{"tail no final newline", &TailRequest{Path: f.p("nonl"), Lines: ptr[int64](1)}, "b", UnitLines, 1, 2},
		{"view range", &ViewRequest{Path: f.p("f"), Offset: 4, Size: 3}, "two", UnitBytes, 4, 7},
		{"view whole", &ViewRequest{Path: f.p("f")}, text, UnitBytes, 0, 19},
		{"view past end", &ViewRequest{Path: f.p("f"), Offset: 100, Size: 3}, "", UnitBytes, 19, 19},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := content(t, f.mustRun(tc.args))
			if c.Content != tc.want || c.ContentType != tc.unit || c.StartPosition != tc.start || c.EndPosition != tc.end {
				t.Errorf("got %+v, want %q %s [%d,%d)", c, tc.want, tc.unit, tc.start, tc.end)
			}
		})
	}

	for _, tc := range []struct {
		name string
		args OpArgs
		l    Limits
		kind Kind
	}{
		{"head both", &HeadRequest{Path: f.p("f"), Lines: ptr[int64](1), Bytes: ptr[int64](1)}, Limits{}, KindInvalid},
		{"head neither", &HeadRequest{Path: f.p("f")}, Limits{}, KindInvalid},
		{"tail negative", &TailRequest{Path: f.p("f"), Lines: ptr[int64](-1)}, Limits{}, KindInvalid},
		{"head directory", &HeadRequest{Path: f.p("."), Lines: ptr[int64](1)}, Limits{}, KindInvalid},
		{"head over limit", &HeadRequest{Path: f.p("f"), Bytes: ptr[int64](10)}, Limits{Head: 4}, KindTooLarge},
		{"head lines over limit", &HeadRequest{Path: f.p("f"), Lines: ptr[int64](3)}, Limits{Head: 4}, KindTooLarge},
		{"tail over limit", &TailRequest{Path: f.p("f"), Lines: ptr[int64](3)}, Limits{Tail: 4}, KindTooLarge},
		{"view whole over limit", &ViewRequest{Path: f.p("f")}, Limits{View: 4}, KindTooLarge},
		{"view size over limit", &ViewRequest{Path: f.p("f"), Size: 5}, Limits{View: 4}, KindTooLarge},
		{"view default limit", &ViewRequest{Path: f.p("f"), Size: DefaultSizeLimit + 1}, Limits{}, KindTooLarge},
		{"view missing", &ViewRequest{Path: f.p("nope")}, Limits{}, KindNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := f.runLimits(tc.args, tc.l, nil)
			wantKind(t, err, tc.kind)
		})
	}
	// Within the limit exactly.
	c := content(t, mustLimits(t, f, &HeadRequest{Path: f.p("f"), Bytes: ptr[int64](4)}, Limits{Head: 4}))
	if c.Content != "one\n" {
		t.Errorf("head at limit = %q", c.Content)
	}
}

func mustLimits(t *testing.T, f *fixture, args OpArgs, l Limits) Result {
	t.Helper()
	res, err := f.runLimits(args, l, nil)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestChecksum(t *testing.T) {
	f := newFixture(t)
	f.write("a", "hello\n")
	sum := sha256.Sum256([]byte("hello\n"))
	got := f.mustRun(&ChecksumRequest{Path: f.p("a")}).Output.(FileChecksum)
	if got.Algorithm != "SHA-256" || got.Checksum != hex.EncodeToString(sum[:]) {
		t.Errorf("checksum = %+v", got)
	}
	_, err := f.run(&ChecksumRequest{Path: f.p(".")})
	wantKind(t, err, KindInvalid)
}

func TestFile(t *testing.T) {
	f := newFixture(t)
	f.write("text", "plain words\n")
	f.write("utf", "café\n")
	f.write("empty", "")
	f.write("bin", "\x00\x01\x02\x03")
	f.write("gz", "\x1f\x8b\x08\x00rest")
	f.write("sh", "#!/bin/sh\necho hi\n")
	f.mkdir("dir")
	f.symlink("text", "link")
	if err := syscall.Mkfifo(f.local("fifo"), 0o644); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]string{
		"text":  "ASCII text",
		"utf":   "Unicode text, UTF-8 text",
		"empty": "empty",
		"bin":   "data",
		"gz":    "gzip compressed data",
		"sh":    "script, ASCII text executable",
		"dir":   "directory",
		"link":  "symbolic link to text",
		"fifo":  "fifo (named pipe)",
	} {
		if got := f.mustRun(&FileRequest{Path: f.p(p)}).Output; got != want {
			t.Errorf("file %s = %q, want %q", p, got, want)
		}
	}
}

func TestMkdir(t *testing.T) {
	f := newFixture(t)
	got := f.mustRun(&MkdirRequest{Path: f.p("new")}).Output.(File)
	if got.Name != "new" || got.Type != "directory" {
		t.Errorf("mkdir = %+v", got)
	}
	_, err := f.run(&MkdirRequest{Path: f.p("new")})
	wantKind(t, err, KindExists)
	_, err = f.run(&MkdirRequest{Path: f.p("x/y/z")})
	wantKind(t, err, KindNotFound)
	f.mustRun(&MkdirRequest{Path: f.p("x/y/z"), Parent: true})
	f.mustRun(&MkdirRequest{Path: f.p("x/y/z"), Parent: true})
	if info, err := os.Stat(f.local("x/y/z")); err != nil || !info.IsDir() {
		t.Errorf("x/y/z not created: %v", err)
	}
}

func TestRm(t *testing.T) {
	f := newFixture(t)
	f.write("a", "a")
	f.write("d/e/f", "f")
	f.symlink(f.outside, "out")
	before := f.snapshot()
	f.mustRun(&RmRequest{Path: f.p("a")})
	f.mustRun(&RmRequest{Path: f.p("d")})
	f.mustRun(&RmRequest{Path: f.p("out")})
	for _, p := range []string{"a", "d", "out"} {
		if f.exists(p) {
			t.Errorf("%s still exists", p)
		}
	}
	f.assertOutsideUnchanged(before)
	_, err := f.run(&RmRequest{Path: f.p("a")})
	wantKind(t, err, KindNotFound)
	_, err = f.run(&RmRequest{Path: facRoot})
	wantKind(t, err, KindInvalid)
}

func TestMv(t *testing.T) {
	f := newFixture(t)
	f.write("a", "A")
	f.mkdir("dir")
	got := f.mustRun(&MoveRequest{Path: f.p("a"), TargetPath: f.p("b")}).Output.(File)
	if got.Name != "b" || f.read("b") != "A" || f.exists("a") {
		t.Errorf("mv a b: %+v", got)
	}
	got = f.mustRun(&MoveRequest{Path: f.p("b"), TargetPath: f.p("dir")}).Output.(File)
	if got.Name != "b" || f.read("dir/b") != "A" {
		t.Errorf("mv b dir: %+v", got)
	}
	_, err := f.run(&MoveRequest{Path: f.p("dir"), TargetPath: f.p("dir/sub")})
	wantKind(t, err, KindInvalid)
	_, err = f.run(&MoveRequest{Path: f.p("nope"), TargetPath: f.p("x")})
	wantKind(t, err, KindNotFound)
	_, err = f.run(&MoveRequest{Path: facRoot, TargetPath: f.p("x")})
	wantKind(t, err, KindInvalid)

	// source_path is accepted for path.
	req := Request{Op: OpMv, Root: facRoot, Args: []byte(`{"source_path":"` + f.p("dir/b") + `","target_path":"` + f.p("c") + `"}`)}
	if _, err := Run(f.root, facRoot, req); err != nil {
		t.Fatal(err)
	}
	if f.read("c") != "A" {
		t.Error("mv with source_path did not move")
	}
}

func TestCp(t *testing.T) {
	f := newFixture(t)
	f.write("a", "A")
	f.write("d/x", "X")
	f.symlink("x", "d/lx")
	if err := os.Chmod(f.local("d/x"), 0o640); err != nil {
		t.Fatal(err)
	}
	f.mkdir("into")

	got := f.mustRun(&CopyRequest{Path: f.p("a"), TargetPath: f.p("b")}).Output.(File)
	if got.Name != "b" || f.read("b") != "A" || f.read("a") != "A" {
		t.Errorf("cp a b: %+v", got)
	}
	f.mustRun(&CopyRequest{Path: f.p("d"), TargetPath: f.p("d2")})
	if f.read("d2/x") != "X" {
		t.Error("cp -r did not copy d/x")
	}
	if l, err := os.Readlink(f.local("d2/lx")); err != nil || l != "x" {
		t.Errorf("cp -r: d2/lx = %q, %v; want a link to x", l, err)
	}
	if info, _ := os.Stat(f.local("d2/x")); info.Mode().Perm() != 0o640 {
		t.Errorf("cp did not keep the mode: %v", info.Mode())
	}
	f.mustRun(&CopyRequest{Path: f.p("d"), TargetPath: f.p("into")})
	if f.read("into/d/x") != "X" {
		t.Error("cp into an existing directory")
	}
	f.mustRun(&CopyRequest{Path: f.p("d"), TargetPath: f.p("d3"), Dereference: true})
	if info, err := os.Lstat(f.local("d3/lx")); err != nil || !info.Mode().IsRegular() {
		t.Errorf("cp -L: d3/lx is %v, %v; want a regular file", info, err)
	}
	_, err := f.run(&CopyRequest{Path: f.p("d"), TargetPath: f.p("d/inner")})
	wantKind(t, err, KindInvalid)
	_, err = f.run(&CopyRequest{Path: f.p("a"), TargetPath: f.p("a")})
	wantKind(t, err, KindInvalid)

	// A copy reaching its own output through a link is refused.
	f.symlink("d", "dlink")
	_, err = f.run(&CopyRequest{Path: f.p("d"), TargetPath: f.p("dlink/again")})
	wantKind(t, err, KindInvalid)
}

func TestSymlink(t *testing.T) {
	f := newFixture(t)
	f.write("dir/target", "T")
	f.mkdir("links")
	got := f.mustRun(&SymlinkRequest{Path: f.p("dir/target"), LinkPath: f.p("links/l")}).Output.(File)
	if got.Type != "symlink" || got.LinkTarget == nil || *got.LinkTarget != "../dir/target" {
		t.Errorf("symlink = %+v", got)
	}
	if f.read("links/l") != "T" {
		t.Error("link does not resolve to the target")
	}
	v := content(t, f.mustRun(&ViewRequest{Path: f.p("links/l")}))
	if v.Content != "T" {
		t.Errorf("view through link = %q", v.Content)
	}
	_, err := f.run(&SymlinkRequest{Path: f.p("dir/target"), LinkPath: f.p("links/l")})
	wantKind(t, err, KindExists)
}

func TestChmod(t *testing.T) {
	f := newFixture(t)
	f.write("a", "A")
	f.symlink("a", "l")
	if got := f.mustRun(&ChmodRequest{Path: f.p("a"), Mode: "750"}).Output.(File); got.Permissions != "rwxr-x---" {
		t.Errorf("chmod 750 = %s", got.Permissions)
	}
	if got := f.mustRun(&ChmodRequest{Path: f.p("l"), Mode: "0o4755"}).Output.(File); got.Permissions != "rwsr-xr-x" || got.Name != "l" {
		t.Errorf("chmod 4755 via link = %+v", got)
	}
	if info, _ := os.Stat(f.local("a")); info.Mode()&fs.ModeSetuid == 0 {
		t.Error("setuid not set on the link target")
	}
	for _, m := range []string{"", "9", "abc", "77777", "-1"} {
		_, err := f.run(&ChmodRequest{Path: f.p("a"), Mode: m})
		wantKind(t, err, KindInvalid)
	}
}

func TestChown(t *testing.T) {
	f := newFixture(t)
	f.write("a", "A")
	_, err := f.run(&ChownRequest{Path: f.p("a"), Owner: "root"})
	if !errors.Is(err, ErrNotSupported) || ExitCode(err) != ExitNotSupported {
		t.Errorf("chown: %v (exit %d)", err, ExitCode(err))
	}
}

func TestUploadDownload(t *testing.T) {
	f := newFixture(t)
	data := []byte("binary\x00\xff\xfe data")
	if _, err := f.runLimits(&UploadRequest{Path: f.p("up.bin")}, Limits{}, data); err != nil {
		t.Fatal(err)
	}
	if f.read("up.bin") != string(data) {
		t.Error("upload content differs")
	}
	got := f.mustRun(&DownloadRequest{Path: f.p("up.bin")}).Output.(string)
	if dec, err := base64.StdEncoding.DecodeString(got); err != nil || string(dec) != string(data) {
		t.Errorf("download = %q (%v)", got, err)
	}
	// Upload replaces.
	if _, err := f.runLimits(&UploadRequest{Path: f.p("up.bin")}, Limits{}, []byte("new")); err != nil || f.read("up.bin") != "new" {
		t.Errorf("re-upload: %v", err)
	}

	_, err := f.runLimits(&UploadRequest{Path: f.p("big")}, Limits{Upload: 4}, []byte("12345"))
	wantKind(t, err, KindTooLarge)
	if f.exists("big") {
		t.Error("oversized upload was written")
	}
	_, err = f.runLimits(&UploadRequest{Path: f.p("ok")}, Limits{Upload: 4}, []byte("1234"))
	if err != nil {
		t.Errorf("upload at the limit: %v", err)
	}
	_, err = f.runLimits(&DownloadRequest{Path: f.p("up.bin")}, Limits{Download: 2}, nil)
	wantKind(t, err, KindTooLarge)
	_, err = f.run(&UploadRequest{Path: f.p("nocontent")})
	wantKind(t, err, KindInvalid)
	f.mkdir("dir")
	_, err = f.runLimits(&UploadRequest{Path: f.p("dir")}, Limits{}, []byte("x"))
	wantKind(t, err, KindInvalid)
	_, err = f.run(&DownloadRequest{Path: f.p("dir")})
	wantKind(t, err, KindInvalid)
}

func TestRequestValidation(t *testing.T) {
	f := newFixture(t)
	for name, req := range map[string]Request{
		"unknown op":    {Op: "frob", Args: []byte(`{}`)},
		"no args":       {Op: OpLs},
		"bad args json": {Op: OpLs, Args: []byte(`{"path": 3}`)},
		"no path":       {Op: OpLs, Args: []byte(`{}`)},
		"relative path": {Op: OpLs, Args: []byte(`{"path": "fac/home"}`)},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Run(f.root, facRoot, req)
			wantKind(t, err, KindInvalid)
		})
	}
	_, err := Run(f.root, "relative", Request{Op: OpLs, Args: []byte(`{"path":"/x"}`)})
	wantKind(t, err, KindInvalid)
}
