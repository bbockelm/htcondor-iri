package fsop

import (
	"archive/tar"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// setHook installs fn as the test hook for the duration of the test. Tests
// that set it do not run in parallel.
func setHook(t *testing.T, fn func(stage, rel string)) {
	t.Helper()
	testHook = fn
	t.Cleanup(func() { testHook = nil })
}

// swapToLink replaces directory d of the fixture by a link to the matching
// directory outside the root.
func (f *fixture) swapToLink(rel string, absolute bool) error {
	if err := os.Rename(f.local(rel), f.local(rel)+".real"); err != nil {
		return err
	}
	target := filepath.Join(f.outside, "d")
	if !absolute {
		target, _ = filepath.Rel(filepath.Dir(f.local(rel)), target)
	}
	return os.Symlink(target, f.local(rel))
}

// swapBack undoes swapToLink.
func (f *fixture) swapBack(rel string) error {
	if err := os.Remove(f.local(rel)); err != nil {
		return err
	}
	return os.Rename(f.local(rel)+".real", f.local(rel))
}

// raceOps are operations that act inside directory d, or on it.
func raceOps(f *fixture) map[string]OpArgs {
	return map[string]OpArgs{
		"ls":             &LsRequest{Path: f.p("d"), Recursive: true},
		"stat":           &StatRequest{Path: f.p("d/a.txt"), Dereference: true},
		"head":           &HeadRequest{Path: f.p("d/a.txt"), Lines: ptr[int64](3)},
		"tail":           &TailRequest{Path: f.p("d/a.txt"), Lines: ptr[int64](3)},
		"view":           &ViewRequest{Path: f.p("d/a.txt")},
		"checksum":       &ChecksumRequest{Path: f.p("d/a.txt")},
		"file":           &FileRequest{Path: f.p("d/a.txt")},
		"download":       &DownloadRequest{Path: f.p("d/a.txt")},
		"upload":         &UploadRequest{Path: f.p("d/a.txt")},
		"chmod":          &ChmodRequest{Path: f.p("d/a.txt"), Mode: "600"},
		"mkdir":          &MkdirRequest{Path: f.p("d/new")},
		"rm-in":          &RmRequest{Path: f.p("d/a.txt")},
		"rm-dir":         &RmRequest{Path: f.p("d")},
		"mv-out":         &MoveRequest{Path: f.p("d/a.txt"), TargetPath: f.p("moved")},
		"mv-in":          &MoveRequest{Path: f.p("e/a.txt"), TargetPath: f.p("d/moved")},
		"cp-out":         &CopyRequest{Path: f.p("d"), TargetPath: f.p("copy"), Dereference: true},
		"cp-in":          &CopyRequest{Path: f.p("e"), TargetPath: f.p("d/copy")},
		"symlink-in":     &SymlinkRequest{Path: f.p("e/a.txt"), LinkPath: f.p("d/l")},
		"compress":       &CompressRequest{Path: f.p("d"), TargetPath: f.p("d.tar.gz"), Dereference: true},
		"compress-in":    &CompressRequest{Path: f.p("e"), TargetPath: f.p("d/e.tar.gz")},
		"extract":        &ExtractRequest{Path: f.p("arch.tar.gz"), TargetPath: f.p("d")},
		"extract-nested": &ExtractRequest{Path: f.p("arch.tar.gz"), TargetPath: f.p("d/x")},
	}
}

func racePopulate(t *testing.T, f *fixture) {
	f.write("d/a.txt", "inside d\n")
	f.write("d/sub/b.txt", "inside d/sub\n")
	f.write("e/a.txt", "inside e\n")
	arch := makeTarGz(t, []tarEntry{{name: "x/", typ: tar.TypeDir}, {name: "x/a.txt", body: "from archive"}, {name: "x/y/z.txt", body: "z"}})
	if err := os.WriteFile(f.local("arch.tar.gz"), arch, 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestSwapDuringOperation replaces directory d with a link out of the root
// at each step of each operation, once per run, and checks that the
// operation neither changes nor reveals anything outside the root.
func TestSwapDuringOperation(t *testing.T) {
	ops := raceOps(&fixture{})
	fired := map[string]int{}
	for name := range ops {
		// A dry run counts how often each stage is reached.
		reached := map[string]int{}
		f := newFixture(t)
		racePopulate(t, f)
		setHook(t, func(s, _ string) { reached[s]++ })
		if _, err := f.runLimits(raceOps(f)[name], Limits{}, []byte("UPLOADED")); err != nil {
			t.Fatalf("%s without a swap: %v", name, err)
		}
		testHook = nil
		for _, stage := range []string{"mapped", "preflight", "walk", "member"} {
			for _, absolute := range []bool{true, false} {
				for nth := 1; nth <= min(reached[stage], 3); nth++ {
					t.Run(fmt.Sprintf("%s/%s/%d/abs=%v", name, stage, nth, absolute), func(t *testing.T) {
						f := newFixture(t)
						racePopulate(t, f)
						args := raceOps(f)[name]
						before := f.snapshot()
						seen, swapped := 0, false
						setHook(t, func(s, rel string) {
							if s != stage || swapped {
								return
							}
							if seen++; seen < nth {
								return
							}
							if err := f.swapToLink("d", absolute); err != nil {
								t.Errorf("swap: %v", err)
							}
							swapped = true
						})
						res, err := f.runLimits(args, Limits{}, []byte("UPLOADED"))
						f.assertOutsideUnchanged(before)
						if err == nil && carriesOutside(t, res) {
							t.Errorf("result carries data from outside: %s", mustJSON(t, res))
						}
						if !swapped {
							t.Fatalf("stage %s reached %d times, want %d", stage, seen, nth)
						}
						fired[name]++
						if err != nil && KindOf(err) == KindFailed {
							t.Errorf("unclassified error: %v", err)
						}
					})
				}
			}
		}
	}
	for name := range ops {
		if fired[name] == 0 {
			t.Errorf("%s: no stage was reached; the swap never happened", name)
		}
	}
	t.Logf("swaps per operation: %v", fired)
}

// TestFlipDuringOperations flips d between a directory and a link out of
// the root a bounded number of times, from another goroutine, while
// operations run on it. Every run must leave the outside untouched and
// return nothing from it.
func TestFlipDuringOperations(t *testing.T) {
	const flips = 400
	f := newFixture(t)
	racePopulate(t, f)
	before := f.snapshot()

	done := make(chan error, 1)
	go func() {
		for i := range flips {
			if err := f.swapToLink("d", i%2 == 0); err != nil {
				done <- err
				return
			}
			if err := f.swapBack("d"); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()

	// Operations that never create d itself, so the flipper always finds
	// d where it left it.
	names := []string{"ls", "stat", "head", "tail", "view", "checksum", "file", "download", "upload", "chmod", "mkdir", "cp-out", "cp-in", "symlink-in", "compress", "compress-in"}
	ok, failed := map[string]int{}, map[string]int{}
	running := true
	for i := 0; running; i++ {
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("flipper: %v", err)
			}
			running = false
		default:
		}
		name := names[i%len(names)]
		args := raceOps(f)[name]
		// Unique targets for the operations that create.
		switch a := args.(type) {
		case *MkdirRequest:
			a.Path = f.p(fmt.Sprintf("d/new%d", i))
		case *CopyRequest:
			a.TargetPath += fmt.Sprint(i)
		case *SymlinkRequest:
			a.LinkPath += fmt.Sprint(i)
		case *CompressRequest:
			a.TargetPath += fmt.Sprint(i)
		}
		res, err := f.runLimits(args, Limits{}, []byte("UPLOADED"))
		if err != nil {
			if failed[name] == 0 {
				t.Logf("%s first failure: %v", name, err)
			}
			failed[name]++
			if KindOf(err) == KindFailed {
				t.Errorf("%s: unclassified error: %v", name, err)
			}
			continue
		}
		ok[name]++
		if carriesOutside(t, res) {
			t.Fatalf("%s returned data from outside: %s", name, mustJSON(t, res))
		}
	}
	f.assertOutsideUnchanged(before)
	t.Logf("%d flips; succeeded %v; failed %v", flips, ok, failed)
}
