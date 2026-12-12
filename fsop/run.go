package fsop

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

// testHook, when set by a test, runs at fixed points of an operation: after
// the request's paths are mapped ("mapped"), after an operation's own checks
// and before it acts ("preflight"), and before each entry of a tree walk or
// archive ("walk", "member"). Tests use it to change the filesystem between
// steps.
var testHook func(stage, rel string)

func hook(stage, rel string) {
	if testHook != nil {
		testHook(stage, rel)
	}
}

// Run performs req beneath root. rootPath is the absolute facility path at
// which root is mounted; every path in the request must lie beneath it.
// req.Op names the operation.
//
// The returned error is an *Error; KindOf and ExitCode classify it.
func Run(root *os.Root, rootPath string, req Request) (Result, error) {
	op := req.Op
	if !op.Valid() {
		return Result{}, errorf(KindInvalid, op, "", "unknown operation %q", op)
	}
	rp, err := cleanRoot(rootPath)
	if err != nil {
		return Result{}, errorf(KindInvalid, op, "", "root %q: %v", rootPath, err)
	}
	args, err := req.DecodeArgs(op)
	if err != nil {
		return Result{}, err
	}
	r := &runner{root: root, rootPath: rp, op: op, limits: req.Limits, content: req.Content}
	out, err := r.run(args)
	if err != nil {
		return Result{}, err
	}
	return Result{Output: out}, nil
}

// ErrorResult is the result.json content for a failed operation.
func ErrorResult(err error) Result {
	return Result{Output: "Error: " + err.Error()}
}

type runner struct {
	root     *os.Root
	rootPath string
	op       Op
	limits   Limits
	content  io.Reader
	// created holds the directories cp has made, so a copy that reaches
	// its own output is refused.
	created []fs.FileInfo
}

func (r *runner) run(args OpArgs) (any, error) {
	switch a := args.(type) {
	case *LsRequest:
		return r.ls(a)
	case *StatRequest:
		return r.stat(a)
	case *HeadRequest:
		return r.head(a)
	case *TailRequest:
		return r.tail(a)
	case *ViewRequest:
		return r.view(a)
	case *ChecksumRequest:
		return r.checksum(a)
	case *FileRequest:
		return r.file(a)
	case *MkdirRequest:
		return r.mkdir(a)
	case *RmRequest:
		return r.rm(a)
	case *MoveRequest:
		return r.mv(a)
	case *CopyRequest:
		return r.cp(a)
	case *SymlinkRequest:
		return r.symlink(a)
	case *ChmodRequest:
		return r.chmod(a)
	case *ChownRequest:
		return nil, errorf(KindNotSupported, r.op, a.Path, "changing file ownership is not supported")
	case *CompressRequest:
		return r.compress(a)
	case *ExtractRequest:
		return r.extract(a)
	case *UploadRequest:
		return r.upload(a)
	case *DownloadRequest:
		return r.download(a)
	}
	return nil, errorf(KindInvalid, r.op, "", "unhandled request type %T", args)
}

// resolve maps the facility path p, named by field in the request.
func (r *runner) resolve(field, p string) (string, error) {
	if p == "" {
		return "", errorf(KindInvalid, r.op, "", "%s is required", field)
	}
	rel, err := MapPath(r.rootPath, p)
	if err != nil {
		k := KindInvalid
		if errors.Is(err, errOutside) || errors.Is(err, errDotDot) {
			k = KindOutsideRoot
		}
		return "", newError(k, r.op, p, fmt.Errorf("%s: %w", field, err))
	}
	hook("mapped", rel)
	return rel, nil
}

func (r *runner) fpath(rel string) string { return FacilityPath(r.rootPath, rel) }

func (r *runner) wrap(rel string, err error) error { return wrap(r.op, r.fpath(rel), err) }

// fileResult is the File for rel, following a final symbolic link when
// follow is set.
func (r *runner) fileResult(rel string, follow bool) (File, error) {
	var info fs.FileInfo
	var err error
	if follow {
		info, err = r.root.Stat(rel)
	} else {
		info, err = r.root.Lstat(rel)
	}
	if err != nil {
		return File{}, r.wrap(rel, err)
	}
	return r.entry(rel, path.Base(r.fpath(rel)), info, false, false), nil
}

// entry is the File for rel. With deref, a symbolic link is described by
// its target when the target is reachable.
func (r *runner) entry(rel, name string, info fs.FileInfo, deref, numeric bool) File {
	var target string
	if info.Mode()&fs.ModeSymlink != 0 {
		if deref {
			if st, err := r.root.Stat(rel); err == nil {
				return makeFile(name, st, "", numeric)
			}
		}
		target, _ = r.root.Readlink(rel)
	}
	return makeFile(name, info, target, numeric)
}

// openRegular opens rel for reading and refuses anything but a regular file.
func (r *runner) openRegular(rel string) (*os.File, fs.FileInfo, error) {
	f, err := r.root.OpenFile(rel, readFlags, 0)
	if err != nil {
		return nil, nil, r.wrap(rel, err)
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, r.wrap(rel, err)
	}
	if !info.Mode().IsRegular() {
		f.Close()
		what := "not a regular file"
		if info.IsDir() {
			what = "is a directory"
		}
		return nil, nil, errorf(KindInvalid, r.op, r.fpath(rel), "%s", what)
	}
	return f, info, nil
}

func (r *runner) ls(a *LsRequest) (any, error) {
	rel, err := r.resolve("path", a.Path)
	if err != nil {
		return nil, err
	}
	info, err := r.root.Lstat(rel)
	if err != nil {
		return nil, r.wrap(rel, err)
	}
	dir := info.IsDir()
	if info.Mode()&fs.ModeSymlink != 0 {
		// A link named on the command line is listed through, as ls does
		// for a directory argument.
		if st, err := r.root.Stat(rel); err == nil && st.IsDir() {
			dir = true
		}
	}
	if !dir {
		return []File{r.entry(rel, path.Base(r.fpath(rel)), info, a.Dereference, a.NumericUID)}, nil
	}
	out := []File{}
	if err := r.lsDir(a, rel, "", &out, true); err != nil {
		return nil, err
	}
	return out, nil
}

func (r *runner) lsDir(a *LsRequest, rel, prefix string, out *[]File, top bool) error {
	names, err := r.readDirNames(rel)
	if err != nil {
		if top {
			return err
		}
		// A subdirectory the user cannot read is listed but not entered.
		return nil
	}
	for _, name := range names {
		if !a.ShowHidden && strings.HasPrefix(name, ".") {
			continue
		}
		child := path.Join(rel, name)
		hook("walk", child)
		info, err := r.root.Lstat(child)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return r.wrap(child, err)
		}
		if len(*out) >= r.limits.lsEntries() {
			return errorf(KindTooLarge, r.op, r.fpath(rel), "listing exceeds %d entries", r.limits.lsEntries())
		}
		*out = append(*out, r.entry(child, prefix+name, info, a.Dereference, a.NumericUID))
		if a.Recursive && info.IsDir() {
			if err := r.lsDir(a, child, prefix+name+"/", out, false); err != nil {
				return err
			}
		}
	}
	return nil
}

// readDirNames lists the directory rel, sorted.
func (r *runner) readDirNames(rel string) ([]string, error) {
	f, err := r.root.OpenFile(rel, readFlags, 0)
	if err != nil {
		return nil, r.wrap(rel, err)
	}
	defer f.Close()
	names, err := f.Readdirnames(-1)
	if err != nil {
		return nil, r.wrap(rel, err)
	}
	slices.Sort(names)
	return names, nil
}

func (r *runner) stat(a *StatRequest) (any, error) {
	rel, err := r.resolve("path", a.Path)
	if err != nil {
		return nil, err
	}
	var info fs.FileInfo
	if a.Dereference {
		info, err = r.root.Stat(rel)
	} else {
		info, err = r.root.Lstat(rel)
	}
	if err != nil {
		return nil, r.wrap(rel, err)
	}
	return statOf(info), nil
}

func (r *runner) checksum(a *ChecksumRequest) (any, error) {
	rel, err := r.resolve("path", a.Path)
	if err != nil {
		return nil, err
	}
	f, _, err := r.openRegular(rel)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return nil, r.wrap(rel, err)
	}
	return FileChecksum{Algorithm: "SHA-256", Checksum: hex.EncodeToString(h.Sum(nil))}, nil
}

func (r *runner) file(a *FileRequest) (any, error) {
	rel, err := r.resolve("path", a.Path)
	if err != nil {
		return nil, err
	}
	info, err := r.root.Lstat(rel)
	if err != nil {
		return nil, r.wrap(rel, err)
	}
	m := info.Mode()
	switch {
	case m&fs.ModeSymlink != 0:
		target, err := r.root.Readlink(rel)
		if err != nil {
			return nil, r.wrap(rel, err)
		}
		return "symbolic link to " + target, nil
	case m.IsDir():
		return "directory", nil
	case m&fs.ModeNamedPipe != 0:
		return "fifo (named pipe)", nil
	case m&fs.ModeSocket != 0:
		return "socket", nil
	case m&fs.ModeCharDevice != 0:
		return "character special", nil
	case m&fs.ModeDevice != 0:
		return "block special", nil
	}
	f, _, err := r.openRegular(rel)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	buf := make([]byte, 4096)
	n, err := io.ReadFull(f, buf)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, r.wrap(rel, err)
	}
	return describe(buf[:n]), nil
}

func (r *runner) mkdir(a *MkdirRequest) (any, error) {
	rel, err := r.resolve("path", a.Path)
	if err != nil {
		return nil, err
	}
	if a.Parent {
		err = r.root.MkdirAll(rel, 0o777)
	} else {
		err = r.root.Mkdir(rel, 0o777)
	}
	if err != nil {
		return nil, r.wrap(rel, err)
	}
	return r.fileResult(rel, true)
}

func (r *runner) rm(a *RmRequest) (any, error) {
	rel, err := r.resolve("path", a.Path)
	if err != nil {
		return nil, err
	}
	if rel == "." {
		return nil, errorf(KindInvalid, r.op, a.Path, "refusing to remove the filesystem root")
	}
	if _, err := r.root.Lstat(rel); err != nil {
		return nil, r.wrap(rel, err)
	}
	hook("preflight", rel)
	if err := r.root.RemoveAll(rel); err != nil {
		return nil, r.wrap(rel, err)
	}
	return "Removed " + r.fpath(rel), nil
}

// destination is where mv or cp puts src given target dst: inside dst when
// dst is an existing directory, else dst itself.
func (r *runner) destination(src, dst string) string {
	if st, err := r.root.Stat(dst); err == nil && st.IsDir() {
		return path.Join(dst, path.Base(src))
	}
	return dst
}

// within reports whether rel is a or lies beneath it.
func within(rel, a string) bool {
	return a == "." || rel == a || strings.HasPrefix(rel, a+"/")
}

func (r *runner) srcDst(src, dst string) (string, string, error) {
	s, err := r.resolve("path", src)
	if err != nil {
		return "", "", err
	}
	d, err := r.resolve("target_path", dst)
	if err != nil {
		return "", "", err
	}
	if s == "." {
		return "", "", errorf(KindInvalid, r.op, src, "the filesystem root cannot be the source")
	}
	return s, d, nil
}

func (r *runner) mv(a *MoveRequest) (any, error) {
	src, dst, err := r.srcDst(a.Path, a.TargetPath)
	if err != nil {
		return nil, err
	}
	info, err := r.root.Lstat(src)
	if err != nil {
		return nil, r.wrap(src, err)
	}
	final := r.destination(src, dst)
	if final == src {
		return r.fileResult(final, false)
	}
	if info.IsDir() && within(final, src) {
		return nil, errorf(KindInvalid, r.op, a.Path, "cannot move a directory into itself")
	}
	hook("preflight", src)
	err = r.root.Rename(src, final)
	if errors.Is(err, syscall.EXDEV) {
		if err = r.copyTree(src, final, false); err == nil {
			err = r.root.RemoveAll(src)
		}
	}
	if err != nil {
		return nil, r.wrap(final, err)
	}
	return r.fileResult(final, false)
}

func (r *runner) cp(a *CopyRequest) (any, error) {
	src, dst, err := r.srcDst(a.Path, a.TargetPath)
	if err != nil {
		return nil, err
	}
	var info fs.FileInfo
	if a.Dereference {
		info, err = r.root.Stat(src)
	} else {
		info, err = r.root.Lstat(src)
	}
	if err != nil {
		return nil, r.wrap(src, err)
	}
	final := r.destination(src, dst)
	if final == src {
		return nil, errorf(KindInvalid, r.op, a.Path, "source and target are the same file")
	}
	if info.IsDir() && within(final, src) {
		return nil, errorf(KindInvalid, r.op, a.Path, "cannot copy a directory into itself")
	}
	hook("preflight", src)
	if err := r.copyTree(src, final, a.Dereference); err != nil {
		return nil, err
	}
	return r.fileResult(final, false)
}

// copyTree copies src to dst recursively. Symbolic links are copied as
// links unless deref is set, in which case they are followed (within the
// root).
func (r *runner) copyTree(src, dst string, deref bool) error {
	hook("walk", src)
	var info fs.FileInfo
	var err error
	if deref {
		info, err = r.root.Stat(src)
	} else {
		info, err = r.root.Lstat(src)
	}
	if err != nil {
		return r.wrap(src, err)
	}
	m := info.Mode()
	switch {
	case m&fs.ModeSymlink != 0:
		target, err := r.root.Readlink(src)
		if err != nil {
			return r.wrap(src, err)
		}
		return r.wrap(dst, r.root.Symlink(target, dst))
	case m.IsDir():
		for _, c := range r.created {
			if os.SameFile(c, info) {
				return errorf(KindInvalid, r.op, r.fpath(src), "cannot copy a directory into itself")
			}
		}
		if err := r.root.Mkdir(dst, m.Perm()|0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return r.wrap(dst, err)
		}
		dinfo, err := r.root.Stat(dst)
		if err != nil {
			return r.wrap(dst, err)
		}
		if !dinfo.IsDir() {
			return errorf(KindExists, r.op, r.fpath(dst), "exists and is not a directory")
		}
		r.created = append(r.created, dinfo)
		names, err := r.readDirNames(src)
		if err != nil {
			return err
		}
		for _, name := range names {
			if err := r.copyTree(path.Join(src, name), path.Join(dst, name), deref); err != nil {
				return err
			}
		}
		return nil
	case m.IsRegular():
		in, _, err := r.openRegular(src)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := r.root.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, m.Perm())
		if err != nil {
			return r.wrap(dst, err)
		}
		if _, err := io.Copy(out, in); err != nil {
			out.Close()
			return r.wrap(dst, err)
		}
		return r.wrap(dst, out.Close())
	}
	return errorf(KindNotSupported, r.op, r.fpath(src), "cannot copy a %s", fileType(m))
}

func (r *runner) symlink(a *SymlinkRequest) (any, error) {
	target, err := r.resolve("path", a.Path)
	if err != nil {
		return nil, err
	}
	link, err := r.resolve("link_path", a.LinkPath)
	if err != nil {
		return nil, err
	}
	if link == "." {
		return nil, errorf(KindExists, r.op, a.LinkPath, "the filesystem root exists")
	}
	// The link is written relative to the directory it is made in, so
	// that it resolves to the same place under any mount point and inside
	// os.Root, which refuses absolute links. That directory is link_path's
	// directory with its symbolic links resolved: ".." in the link's
	// content climbs real directories, not the links link_path went through.
	dir, err := r.realDir(path.Dir(link))
	if err != nil {
		return nil, err
	}
	content, err := filepath.Rel(dir, target)
	if err != nil {
		return nil, errorf(KindInvalid, r.op, a.Path, "%v", err)
	}
	content = filepath.ToSlash(content)
	if err := r.root.Symlink(content, path.Join(dir, path.Base(link))); err != nil {
		return nil, r.wrap(link, err)
	}
	return r.fileResult(link, false)
}

// maxLinks is how many symbolic links realDir follows before it gives up,
// as Linux's MAXSYMLINKS.
const maxLinks = 40

// realDir is rel with every symbolic link along it resolved, as a path
// relative to the root with no link in it. It refuses a link that leads out
// of the root or is absolute, as os.Root does.
func (r *runner) realDir(rel string) (string, error) {
	cur, links := ".", 0
	rest := strings.Split(rel, "/")
	for len(rest) > 0 {
		c := rest[0]
		rest = rest[1:]
		switch c {
		case "", ".":
			continue
		case "..":
			if cur == "." {
				return "", errorf(KindOutsideRoot, r.op, r.fpath(rel), "a symbolic link leads out of the filesystem root")
			}
			cur = path.Dir(cur)
			continue
		}
		next := path.Join(cur, c)
		info, err := r.root.Lstat(next)
		if err != nil {
			return "", r.wrap(next, err)
		}
		if info.Mode()&fs.ModeSymlink == 0 {
			cur = next
			continue
		}
		if links++; links > maxLinks {
			return "", r.wrap(rel, syscall.ELOOP)
		}
		target, err := r.root.Readlink(next)
		if err != nil {
			return "", r.wrap(next, err)
		}
		if strings.HasPrefix(target, "/") {
			return "", errorf(KindOutsideRoot, r.op, r.fpath(next), "symbolic link to absolute path %q", target)
		}
		rest = append(strings.Split(target, "/"), rest...)
	}
	return cur, nil
}

// parseMode parses an octal mode of at most four digits.
func parseMode(s string) (fs.FileMode, error) {
	t := strings.TrimPrefix(strings.TrimPrefix(s, "0o"), "0O")
	if t == "" || len(t) > 4 {
		return 0, fmt.Errorf("mode %q is not an octal mode", s)
	}
	v, err := strconv.ParseUint(t, 8, 32)
	if err != nil {
		return 0, fmt.Errorf("mode %q is not an octal mode", s)
	}
	m := fs.FileMode(v & 0o777)
	if v&0o4000 != 0 {
		m |= fs.ModeSetuid
	}
	if v&0o2000 != 0 {
		m |= fs.ModeSetgid
	}
	if v&0o1000 != 0 {
		m |= fs.ModeSticky
	}
	return m, nil
}

func (r *runner) chmod(a *ChmodRequest) (any, error) {
	rel, err := r.resolve("path", a.Path)
	if err != nil {
		return nil, err
	}
	mode, err := parseMode(a.Mode)
	if err != nil {
		return nil, newError(KindInvalid, r.op, a.Path, err)
	}
	hook("preflight", rel)
	if err := r.root.Chmod(rel, mode); err != nil {
		return nil, r.wrap(rel, err)
	}
	return r.fileResult(rel, true)
}

func (r *runner) download(a *DownloadRequest) (any, error) {
	rel, err := r.resolve("path", a.Path)
	if err != nil {
		return nil, err
	}
	f, info, err := r.openRegular(rel)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	limit := r.limits.download()
	if info.Size() > limit {
		return nil, tooLarge(r.op, r.fpath(rel), info.Size(), limit)
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, r.wrap(rel, err)
	}
	if int64(len(data)) > limit {
		return nil, tooLarge(r.op, r.fpath(rel), int64(len(data)), limit)
	}
	return base64.StdEncoding.EncodeToString(data), nil
}

func (r *runner) upload(a *UploadRequest) (any, error) {
	rel, err := r.resolve("path", a.Path)
	if err != nil {
		return nil, err
	}
	if r.content == nil {
		return nil, errorf(KindInvalid, r.op, a.Path, "no upload content")
	}
	limit := r.limits.upload()
	data, err := io.ReadAll(io.LimitReader(r.content, limit+1))
	if err != nil {
		return nil, errorf(KindFailed, r.op, a.Path, "reading upload content: %v", err)
	}
	if int64(len(data)) > limit {
		return nil, tooLarge(r.op, a.Path, int64(len(data)), limit)
	}
	if st, err := r.root.Stat(rel); err == nil && st.IsDir() {
		return nil, errorf(KindInvalid, r.op, a.Path, "is a directory")
	}
	hook("preflight", rel)
	f, err := r.root.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o666)
	if err != nil {
		return nil, r.wrap(rel, err)
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return nil, r.wrap(rel, err)
	}
	if err := f.Close(); err != nil {
		return nil, r.wrap(rel, err)
	}
	return fmt.Sprintf("Uploaded %d bytes to %s", len(data), r.fpath(rel)), nil
}

func tooLarge(op Op, p string, size, limit int64) error {
	return errorf(KindTooLarge, op, p,
		"%d bytes exceeds the limit of %d bytes for %s; use the storage resource for larger files", size, limit, op)
}
