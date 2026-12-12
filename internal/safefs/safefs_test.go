//go:build unix

package safefs

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func me() Owner { return Owner{UID: os.Geteuid(), GID: os.Getegid()} }

// asOther makes this test's own directories look like another account's,
// as $(LOG) (owned by condor) does to the server.
func asOther(t *testing.T) {
	t.Helper()
	old := geteuid
	geteuid = func() int { return old() + 1 }
	t.Cleanup(func() { geteuid = old })
}

func TestEnsureDir(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "iri")
	if err := EnsureDir(dir, 0o750, Owner{UID: os.Geteuid(), GID: os.Getegid(), Chown: true}); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o750 {
		t.Fatalf("created %v %v", fi, err)
	}
	if err := EnsureDir(dir, 0o750, me()); err != nil {
		t.Errorf("existing own directory: %v", err)
	}

	elsewhere := t.TempDir()
	link := filepath.Join(base, "link")
	if err := os.Symlink(elsewhere, link); err != nil {
		t.Fatal(err)
	}
	if err := EnsureDir(link, 0o755, me()); !errors.Is(err, ErrNotDirectory) {
		t.Errorf("a symbolic link to a directory was accepted: %v", err)
	}
	file := filepath.Join(base, "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := EnsureDir(file, 0o755, me()); !errors.Is(err, ErrNotDirectory) {
		t.Errorf("a file was accepted: %v", err)
	}
	other := Owner{UID: os.Geteuid() + 1, GID: os.Getegid()}
	if err := EnsureDir(dir, 0o755, other); err == nil || !strings.Contains(err.Error(), "owned by uid") {
		t.Errorf("a directory another account owns was accepted: %v", err)
	}
	if os.Geteuid() != 0 {
		if err := EnsureDir("/", 0o755, me()); err == nil {
			t.Error("root's unwritable directory was accepted")
		}
	}
	if err := EnsureDir(filepath.Join(base, "missing", "iri"), 0o755, me()); err == nil {
		t.Error("a directory whose parent is missing was created")
	}
}

func TestWriteFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".iri_address")
	if err := WriteFile(path, []byte("<a>\n"), 0o644, me()); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); string(b) != "<a>\n" {
		t.Errorf("content %q", b)
	}

	// A symbolic link at path is replaced, and its target left alone.
	target := filepath.Join(t.TempDir(), "link-target")
	if err := os.WriteFile(target, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if err := WriteFile(path, []byte("<b>\n"), 0o644, me()); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(target); string(b) != "keep" {
		t.Errorf("the link's target was written: %q", b)
	}
	if fi, _ := os.Lstat(path); fi == nil || !fi.Mode().IsRegular() {
		t.Errorf("path is not a regular file: %v", fi)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Errorf("left behind: %v", entries)
	}

	// A directory that is a symbolic link, or that another account owns,
	// is refused.
	linkDir := filepath.Join(t.TempDir(), "d")
	if err := os.Symlink(dir, linkDir); err != nil {
		t.Fatal(err)
	}
	if err := WriteFile(filepath.Join(linkDir, "x"), nil, 0o644, me()); !errors.Is(err, ErrNotDirectory) {
		t.Errorf("a linked directory was written through: %v", err)
	}
	asOther(t)
	if err := WriteFile(filepath.Join(dir, "y"), nil, 0o644, me()); err == nil {
		t.Error("a file was written into another account's directory")
	}
	if _, err := os.Lstat(filepath.Join(dir, "y")); err == nil {
		t.Error("the file exists")
	}
}

func TestRemoveIf(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".iri_address")
	if err := os.WriteFile(path, []byte("<mine>\nv\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mine := func(b []byte) bool { return strings.HasPrefix(string(b), "<mine>\n") }
	if err := os.WriteFile(path, []byte("<theirs>\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := RemoveIf(path, mine); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); string(b) != "<theirs>\n" {
		t.Errorf("another process's file was changed: %q", b)
	}
	if err := os.WriteFile(path, []byte("<mine>\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := RemoveIf(path, mine); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); err == nil {
		t.Error("own file not removed")
	}
	// A link is not followed.
	target := filepath.Join(t.TempDir(), "link-target")
	if err := os.WriteFile(target, []byte("<mine>\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if err := RemoveIf(path, mine); err == nil {
		t.Error("a symbolic link was followed")
	}
	if _, err := os.Stat(target); err != nil {
		t.Errorf("target gone: %v", err)
	}
	// Nor is one to a file in the same directory.
	inside := filepath.Join(dir, "inside")
	if err := os.WriteFile(inside, []byte("<mine>\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("inside", path); err != nil {
		t.Fatal(err)
	}
	if err := RemoveIf(path, mine); err == nil {
		t.Error("a symbolic link within the directory was followed")
	}
	if err := RemoveIf(filepath.Join(dir, "missing"), mine); err != nil {
		t.Errorf("missing file: %v", err)
	}
}

func TestChownFiles(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "web-sessions.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	o := Owner{UID: os.Geteuid(), GID: os.Getegid(), Chown: true}
	if err := ChownFiles(dir, o, "web-sessions.json", "web-sessions.json.lock"); err != nil {
		t.Errorf("own file (and a missing one): %v", err)
	}
	target := filepath.Join(t.TempDir(), "link-target")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, "linked")); err != nil {
		t.Fatal(err)
	}
	if err := ChownFiles(dir, o, "linked"); err == nil {
		t.Error("a symbolic link was accepted")
	}
	if err := os.Link(filepath.Join(dir, "web-sessions.json"), filepath.Join(dir, "hard")); err != nil {
		t.Fatal(err)
	}
	if err := ChownFiles(dir, o, "hard"); err == nil || !strings.Contains(err.Error(), "links") {
		t.Errorf("a file with two links was accepted: %v", err)
	}
	other := Owner{UID: os.Geteuid() + 1, GID: os.Getegid(), Chown: true}
	if os.Geteuid() != 0 {
		if err := os.Remove(filepath.Join(dir, "hard")); err != nil {
			t.Fatal(err)
		}
		if err := ChownFiles(dir, other, "web-sessions.json"); err == nil || !strings.Contains(err.Error(), "owned by uid") {
			t.Errorf("a file another account owns was accepted: %v", err)
		}
	}
}
