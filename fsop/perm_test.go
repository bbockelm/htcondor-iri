package fsop

import (
	"os"
	"slices"
	"strings"
	"testing"
)

// TestPermissionDenied checks that the kernel's refusals come back as
// KindPermission. It needs a user other than root, for whom mode bits
// apply.
func TestPermissionDenied(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores mode bits")
	}
	f := newFixture(t)
	f.write("noread", "x")
	f.write("closed/f", "x")
	f.write("ro/f", "x")
	f.write("ok", "x")
	chmod := func(rel string, m os.FileMode) {
		if err := os.Chmod(f.local(rel), m); err != nil {
			t.Fatal(err)
		}
	}
	chmod("noread", 0)
	chmod("closed", 0)
	chmod("ro", 0o555)
	t.Cleanup(func() {
		_ = os.Chmod(f.local("closed"), 0o755)
		_ = os.Chmod(f.local("ro"), 0o755)
	})
	if err := os.WriteFile(f.local("a.tar.gz"), makeTarGz(t, []tarEntry{{name: "x", body: "x"}}), 0o644); err != nil {
		t.Fatal(err)
	}

	for name, args := range map[string]OpArgs{
		"view":             &ViewRequest{Path: f.p("noread")},
		"head":             &HeadRequest{Path: f.p("noread"), Lines: ptr[int64](1)},
		"tail":             &TailRequest{Path: f.p("noread"), Lines: ptr[int64](1)},
		"checksum":         &ChecksumRequest{Path: f.p("noread")},
		"download":         &DownloadRequest{Path: f.p("noread")},
		"file":             &FileRequest{Path: f.p("noread")},
		"cp":               &CopyRequest{Path: f.p("noread"), TargetPath: f.p("copy")},
		"compress":         &CompressRequest{Path: f.p("noread"), TargetPath: f.p("n.tar.gz")},
		"ls closed":        &LsRequest{Path: f.p("closed")},
		"stat in closed":   &StatRequest{Path: f.p("closed/f")},
		"view in closed":   &ViewRequest{Path: f.p("closed/f")},
		"upload into ro":   &UploadRequest{Path: f.p("ro/new")},
		"upload over ro":   &UploadRequest{Path: f.p("ro/f")},
		"mkdir in ro":      &MkdirRequest{Path: f.p("ro/new")},
		"rm in ro":         &RmRequest{Path: f.p("ro/f")},
		"mv out of ro":     &MoveRequest{Path: f.p("ro/f"), TargetPath: f.p("moved")},
		"mv into ro":       &MoveRequest{Path: f.p("ok"), TargetPath: f.p("ro/ok")},
		"symlink in ro":    &SymlinkRequest{Path: f.p("ok"), LinkPath: f.p("ro/l")},
		"extract into ro":  &ExtractRequest{Path: f.p("a.tar.gz"), TargetPath: f.p("ro")},
		"compress into ro": &CompressRequest{Path: f.p("ok"), TargetPath: f.p("ro/x.tar.gz")},
	} {
		t.Run(name, func(t *testing.T) {
			chmod("ro/f", 0o444)
			_, err := f.runLimits(args, Limits{}, []byte("new content"))
			wantKind(t, err, KindPermission)
			if ExitCode(err) != ExitPermission {
				t.Errorf("exit code %d", ExitCode(err))
			}
		})
	}

	// A recursive listing lists an unreadable directory without entering it.
	res, err := f.run(&LsRequest{Path: f.p("."), Recursive: true})
	if err != nil {
		t.Fatal(err)
	}
	if n := names(t, res); !slices.Contains(n, "closed") || slices.Contains(n, "closed/f") {
		t.Errorf("recursive listing = %v", n)
	}
}

// TestForeignFiles runs as an unprivileged user against files another user
// (root) owns. The container script that sets FSOP_FOREIGN_ROOT prepares
// that tree:
//
//	$FSOP_FOREIGN_ROOT              root 0755
//	  root-secret.txt               root 0600
//	  root-dir/                     root 0700, with f.txt
//	  public.txt                    root 0644
//	  pubdir/                       root 0755, with f.txt 0644
//	  user/                         the test user, with mine.txt and a.tar.gz
func TestForeignFiles(t *testing.T) {
	dir := os.Getenv("FSOP_FOREIGN_ROOT")
	if dir == "" {
		t.Skip("FSOP_FOREIGN_ROOT not set; run by the container permission check")
	}
	if os.Geteuid() == 0 {
		t.Fatal("must run as an unprivileged user")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	p := func(rel string) string { return dir + "/" + rel }
	run := func(args OpArgs) (Result, error) {
		req, err := NewRequest(dir, Limits{}, args)
		if err != nil {
			t.Fatal(err)
		}
		req.Content = nil
		if args.Op() == OpUpload {
			req.Content = strings.NewReader("overwritten")
		}
		return Run(root, dir, req)
	}

	denied := map[string]OpArgs{
		"view secret":          &ViewRequest{Path: p("root-secret.txt")},
		"checksum secret":      &ChecksumRequest{Path: p("root-secret.txt")},
		"download secret":      &DownloadRequest{Path: p("root-secret.txt")},
		"head secret":          &HeadRequest{Path: p("root-secret.txt"), Bytes: ptr[int64](4)},
		"ls root dir":          &LsRequest{Path: p("root-dir")},
		"view in root dir":     &ViewRequest{Path: p("root-dir/f.txt")},
		"chmod public":         &ChmodRequest{Path: p("public.txt"), Mode: "666"},
		"rm public":            &RmRequest{Path: p("public.txt")},
		"rm in pubdir":         &RmRequest{Path: p("pubdir/f.txt")},
		"upload over public":   &UploadRequest{Path: p("public.txt")},
		"upload into pubdir":   &UploadRequest{Path: p("pubdir/new")},
		"mkdir in pubdir":      &MkdirRequest{Path: p("pubdir/new")},
		"mv into pubdir":       &MoveRequest{Path: p("user/mine.txt"), TargetPath: p("pubdir/mine.txt")},
		"mv public away":       &MoveRequest{Path: p("public.txt"), TargetPath: p("user/public.txt")},
		"cp secret":            &CopyRequest{Path: p("root-secret.txt"), TargetPath: p("user/copy")},
		"compress root dir":    &CompressRequest{Path: p("root-dir"), TargetPath: p("user/r.tar.gz")},
		"extract into pubdir":  &ExtractRequest{Path: p("user/a.tar.gz"), TargetPath: p("pubdir")},
		"symlink into pubdir":  &SymlinkRequest{Path: p("public.txt"), LinkPath: p("pubdir/l")},
		"stat in root dir":     &StatRequest{Path: p("root-dir/f.txt")},
		"file of secret":       &FileRequest{Path: p("root-secret.txt")},
		"tail secret":          &TailRequest{Path: p("root-secret.txt"), Lines: ptr[int64](1)},
		"cp into pubdir":       &CopyRequest{Path: p("user/mine.txt"), TargetPath: p("pubdir/copy")},
		"compress into pubdir": &CompressRequest{Path: p("user/mine.txt"), TargetPath: p("pubdir/m.tar.gz")},
	}
	for name, args := range denied {
		t.Run(name, func(t *testing.T) {
			_, err := run(args)
			wantKind(t, err, KindPermission)
		})
	}

	// What the user may do still works.
	for name, args := range map[string]OpArgs{
		"view public":     &ViewRequest{Path: p("public.txt")},
		"cp public":       &CopyRequest{Path: p("public.txt"), TargetPath: p("user/copy-public")},
		"ls pubdir":       &LsRequest{Path: p("pubdir")},
		"upload own":      &UploadRequest{Path: p("user/new.txt")},
		"symlink to root": &SymlinkRequest{Path: p("root-secret.txt"), LinkPath: p("user/l")},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := run(args); err != nil {
				t.Fatal(err)
			}
		})
	}
	// A link the user made does not let the user read through it.
	_, err = run(&ViewRequest{Path: p("user/l")})
	wantKind(t, err, KindPermission)
}
