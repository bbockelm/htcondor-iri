//go:build unix

// Package safefs creates, replaces and hands over the server's own files
// (its log directory, the address file, the web session files) through an
// os.Root anchored at the directory meant, so that no path, link or
// ".." takes an operation outside it; final components are opened with
// O_NOFOLLOW, new files with O_EXCL under a random name and renamed into
// place, and ownership and modes change through file descriptors.
package safefs

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

// Owner is the account a directory or file belongs to. With Chown, what
// this package creates or hands over is given to UID and GID; without, it
// keeps the process's ids.
type Owner struct {
	UID, GID int
	Chown    bool
}

// Process is the account the process runs as.
func Process() Owner { return Owner{UID: geteuid(), GID: os.Getegid()} }

// geteuid is os.Geteuid; tests stand in another account for it.
var geteuid = os.Geteuid

// ErrNotDirectory is a path that should be a directory and is a file or a
// symbolic link.
var ErrNotDirectory = errors.New("not a directory (a file or a symbolic link)")

func stat(f *os.File) (*syscall.Stat_t, error) {
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return nil, errors.New("no file status")
	}
	return st, nil
}

// openRoot opens dir as an os.Root, refusing dir itself being a symbolic
// link: the directory opened must be the one Lstat finds at dir.
func openRoot(dir string) (*os.Root, *syscall.Stat_t, error) {
	dir = filepath.Clean(dir)
	li, err := os.Lstat(dir)
	if err != nil {
		return nil, nil, err
	}
	if !li.IsDir() {
		return nil, nil, fmt.Errorf("%s: %w", dir, ErrNotDirectory)
	}
	r, err := os.OpenRoot(dir)
	if err != nil {
		return nil, nil, err
	}
	f, err := r.Open(".")
	if err != nil {
		_ = r.Close()
		return nil, nil, err
	}
	st, err := stat(f)
	_ = f.Close()
	lst, _ := li.Sys().(*syscall.Stat_t)
	if err == nil && (lst == nil || lst.Dev != st.Dev || lst.Ino != st.Ino) {
		err = fmt.Errorf("%s changed while it was opened", dir)
	}
	if err != nil {
		_ = r.Close()
		return nil, nil, err
	}
	return r, st, nil
}

// errLink is a symbolic link where a file or directory of the server's is
// expected.
var errLink = errors.New("a symbolic link")

// openNoFollow opens name inside r, refusing a symbolic link at name: the
// file opened must be the one r.Lstat finds there.
func openNoFollow(r *os.Root, name string, flag int) (*os.File, error) {
	li, err := r.Lstat(name)
	if err != nil {
		return nil, err
	}
	if li.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%s: %w", name, errLink)
	}
	f, err := r.OpenFile(name, flag|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	st, err := stat(f)
	lst, _ := li.Sys().(*syscall.Stat_t)
	if err == nil && (lst == nil || lst.Dev != st.Dev || lst.Ino != st.Ino) {
		err = fmt.Errorf("%s changed while it was opened", name)
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// writable reports whether the mode bits of st let uid and gid write.
func writable(st *syscall.Stat_t, uid, gid int) bool {
	perm := uint32(st.Mode) & 0o777
	switch {
	case uid == 0:
		return true
	case int(st.Uid) == uid:
		return perm&0o200 != 0
	case int(st.Gid) == gid:
		return perm&0o020 != 0
	}
	return perm&0o002 != 0
}

// EnsureDir makes dir, whose parent must exist, a directory o can write
// in: a missing one is created inside its parent's os.Root with perm and,
// with o.Chown, given to o through its descriptor; an existing one must be
// a real directory, not a symbolic link, owned by o.UID or by root, and
// writable by o.
func EnsureDir(dir string, perm os.FileMode, o Owner) error {
	dir = filepath.Clean(dir)
	parent, err := os.OpenRoot(filepath.Dir(dir))
	if err != nil {
		return err
	}
	defer func() { _ = parent.Close() }()
	base := filepath.Base(dir)
	created := false
	switch err := parent.Mkdir(base, perm.Perm()); {
	case err == nil:
		created = true
	case errors.Is(err, os.ErrExist):
	default:
		return err
	}
	f, err := openNoFollow(parent, base, os.O_RDONLY|syscall.O_DIRECTORY)
	if errors.Is(err, errLink) || errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENOTDIR) {
		return fmt.Errorf("%s: %w", dir, ErrNotDirectory)
	}
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if created {
		if o.Chown {
			if err := f.Chown(o.UID, o.GID); err != nil {
				return err
			}
		}
		// The umask may have narrowed perm.
		return f.Chmod(perm.Perm())
	}
	st, err := stat(f)
	if err != nil {
		return err
	}
	switch {
	case int(st.Uid) != o.UID && st.Uid != 0:
		return fmt.Errorf("%s: owned by uid %d, not by uid %d or root", dir, st.Uid, o.UID)
	case !writable(st, o.UID, o.GID):
		return fmt.Errorf("%s: not writable by uid %d", dir, o.UID)
	}
	return nil
}

// openOwnRoot opens path's directory, which must be owned by the
// effective user or by root, as an os.Root.
func openOwnRoot(path string) (*os.Root, string, error) {
	path = filepath.Clean(path)
	dir, base := filepath.Dir(path), filepath.Base(path)
	r, st, err := openRoot(dir)
	if err != nil {
		return nil, "", err
	}
	if euid := geteuid(); int(st.Uid) != euid && st.Uid != 0 {
		_ = r.Close()
		return nil, "", fmt.Errorf("%s: owned by uid %d, not by this process (uid %d) or root", dir, st.Uid, euid)
	}
	return r, base, nil
}

// WriteFile replaces path with data: inside an os.Root at path's
// directory (which must be owned by the effective user or root) it creates
// a new file under a random name with O_EXCL, writes it, sets its mode
// and, with o.Chown, its owner through the descriptor, and renames it over
// path. A symbolic link at path is replaced, not followed.
func WriteFile(path string, data []byte, perm os.FileMode, o Owner) error {
	r, base, err := openOwnRoot(path)
	if err != nil {
		return err
	}
	defer func() { _ = r.Close() }()
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return err
	}
	tmp := "." + base + ".tmp-" + hex.EncodeToString(rnd[:])
	f, err := r.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, perm.Perm())
	if err != nil {
		return err
	}
	werr := func() error {
		if _, err := f.Write(data); err != nil {
			return err
		}
		if err := f.Chmod(perm.Perm()); err != nil {
			return err
		}
		if o.Chown {
			if err := f.Chown(o.UID, o.GID); err != nil {
				return err
			}
		}
		return f.Sync()
	}()
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = r.Rename(tmp, base)
	}
	if werr != nil {
		_ = r.Remove(tmp)
		return fmt.Errorf("write %s: %w", path, werr)
	}
	return nil
}

// RemoveIf removes path when matches reports true for the start of its
// content, so a file another process has since written stays. path is
// opened inside an os.Root at its directory without following a symbolic
// link, and nothing is ever truncated.
func RemoveIf(path string, matches func(head []byte) bool) error {
	r, base, err := openOwnRoot(path)
	if err != nil {
		return err
	}
	defer func() { _ = r.Close() }()
	f, err := openNoFollow(r, base, os.O_RDONLY|syscall.O_NONBLOCK)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	head, rerr := io.ReadAll(io.LimitReader(f, 4096))
	_ = f.Close()
	if rerr != nil {
		return rerr
	}
	if !matches(head) {
		return nil
	}
	if err := r.Remove(base); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// ChownFiles gives the files names in dir, where they exist, to o through
// their descriptors, opened inside an os.Root at dir. Each must be a
// regular file with one link, owned by root or already by o; a symbolic
// link is refused.
func ChownFiles(dir string, o Owner, names ...string) error {
	r, _, err := openRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = r.Close() }()
	for _, name := range names {
		path := filepath.Join(dir, name)
		f, err := openNoFollow(r, name, os.O_RDONLY|syscall.O_NONBLOCK)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if errors.Is(err, errLink) || errors.Is(err, syscall.ELOOP) {
			return fmt.Errorf("%s: a symbolic link", path)
		}
		if err != nil {
			return err
		}
		err = func() error {
			defer func() { _ = f.Close() }()
			st, err := stat(f)
			if err != nil {
				return err
			}
			switch {
			case st.Mode&syscall.S_IFMT != syscall.S_IFREG:
				return errors.New("not a regular file")
			case st.Nlink != 1:
				return fmt.Errorf("%d links, want 1", st.Nlink)
			case st.Uid != 0 && int(st.Uid) != o.UID:
				return fmt.Errorf("owned by uid %d, not by root or uid %d", st.Uid, o.UID)
			}
			if o.Chown {
				return f.Chown(o.UID, o.GID)
			}
			return nil
		}()
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
	}
	return nil
}
