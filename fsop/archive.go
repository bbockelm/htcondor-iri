package fsop

import (
	"archive/tar"
	"compress/gzip"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
)

func (r *runner) checkCompression(c, p string) error {
	if c == "" || c == GzipCompression {
		return nil
	}
	return errorf(KindNotSupported, r.op, p, "compression %q is not supported; only %s (tar.gz) is", c, GzipCompression)
}

func (r *runner) compress(a *CompressRequest) (any, error) {
	if err := r.checkCompression(a.Compression, a.Path); err != nil {
		return nil, err
	}
	src, err := r.resolve("path", a.Path)
	if err != nil {
		return nil, err
	}
	dst, err := r.resolve("target_path", a.TargetPath)
	if err != nil {
		return nil, err
	}
	if dst == "." || dst == src {
		return nil, errorf(KindInvalid, r.op, a.TargetPath, "target_path names the source or the root")
	}
	var re *regexp.Regexp
	if a.MatchPattern != nil && *a.MatchPattern != "" {
		re, err = regexp.Compile("^(?:" + *a.MatchPattern + ")$")
		if err != nil {
			return nil, errorf(KindInvalid, r.op, a.Path, "match_pattern: %v", err)
		}
	}
	if _, err := r.root.Lstat(src); err != nil {
		return nil, r.wrap(src, err)
	}

	var suffix [8]byte
	_, _ = rand.Read(suffix[:])
	tmp := path.Join(path.Dir(dst), "."+path.Base(dst)+".fsop-"+hex.EncodeToString(suffix[:]))
	out, err := r.root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
	if err != nil {
		return nil, r.wrap(dst, err)
	}
	ok := false
	defer func() {
		if !ok {
			out.Close()
			_ = r.root.Remove(tmp)
		}
	}()
	gz := gzip.NewWriter(out)
	tw := tar.NewWriter(gz)
	w := &archiver{r: r, tw: tw, re: re, deref: a.Dereference, skip: []string{dst, tmp}}
	name := path.Base(r.fpath(src))
	if name == "/" {
		name = "."
	}
	if err := w.add(src, name, "./"+name, true); err != nil {
		return nil, err
	}
	if err := tw.Close(); err != nil {
		return nil, r.wrap(dst, err)
	}
	if err := gz.Close(); err != nil {
		return nil, r.wrap(dst, err)
	}
	if err := out.Close(); err != nil {
		return nil, r.wrap(dst, err)
	}
	if err := r.root.Rename(tmp, dst); err != nil {
		return nil, r.wrap(dst, err)
	}
	ok = true
	return r.fileResult(dst, false)
}

type archiver struct {
	r         *runner
	tw        *tar.Writer
	re        *regexp.Regexp
	deref     bool
	skip      []string
	ancestors []fs.FileInfo
}

// add writes rel to the archive as name. match is the "./"-relative path
// that match_pattern is tested against.
func (w *archiver) add(rel, name, match string, top bool) error {
	r := w.r
	if slices.Contains(w.skip, rel) {
		return nil
	}
	hook("walk", rel)
	var info fs.FileInfo
	var err error
	if w.deref {
		info, err = r.root.Stat(rel)
	} else {
		info, err = r.root.Lstat(rel)
	}
	if errors.Is(err, fs.ErrNotExist) && !top {
		return nil
	}
	if err != nil {
		return r.wrap(rel, err)
	}
	m := info.Mode()
	switch {
	case m&fs.ModeSymlink != 0:
		if w.re != nil {
			return nil
		}
		target, err := r.root.Readlink(rel)
		if err != nil {
			return r.wrap(rel, err)
		}
		hdr, err := tar.FileInfoHeader(info, target)
		if err != nil {
			return r.wrap(rel, err)
		}
		hdr.Name = name
		return r.wrap(rel, w.tw.WriteHeader(hdr))
	case m.IsDir():
		for _, anc := range w.ancestors {
			if os.SameFile(anc, info) {
				return errorf(KindInvalid, r.op, r.fpath(rel), "directory cycle through a symbolic link")
			}
		}
		if w.re == nil {
			hdr, err := tar.FileInfoHeader(info, "")
			if err != nil {
				return r.wrap(rel, err)
			}
			hdr.Name = name + "/"
			if err := w.tw.WriteHeader(hdr); err != nil {
				return r.wrap(rel, err)
			}
		}
		names, err := r.readDirNames(rel)
		if err != nil {
			return err
		}
		w.ancestors = append(w.ancestors, info)
		defer func() { w.ancestors = w.ancestors[:len(w.ancestors)-1] }()
		for _, n := range names {
			childMatch := match + "/" + n
			if top {
				childMatch = "./" + n
			}
			if err := w.add(path.Join(rel, n), name+"/"+n, childMatch, false); err != nil {
				return err
			}
		}
		return nil
	case m.IsRegular():
		if w.re != nil && !w.re.MatchString(match) {
			return nil
		}
		f, finfo, err := r.openRegular(rel)
		if err != nil {
			return err
		}
		defer f.Close()
		hdr, err := tar.FileInfoHeader(finfo, "")
		if err != nil {
			return r.wrap(rel, err)
		}
		hdr.Name = name
		if err := w.tw.WriteHeader(hdr); err != nil {
			return r.wrap(rel, err)
		}
		if _, err := io.CopyN(w.tw, f, hdr.Size); err != nil {
			return errorf(KindFailed, r.op, r.fpath(rel), "file changed while being archived: %v", err)
		}
		return nil
	}
	// Sockets, FIFOs and devices are left out, as tar leaves out sockets.
	return nil
}

// member checks one archive header and returns its cleaned name, or "" for
// a header that extracts nothing.
func (r *runner) member(hdr *tar.Header, arch string) (string, error) {
	n := hdr.Name
	bad := func(k Kind, format string, args ...any) (string, error) {
		return "", newError(k, r.op, arch, fmt.Errorf("archive member %q: %s", n, fmt.Sprintf(format, args...)))
	}
	switch hdr.Typeflag {
	case tar.TypeXGlobalHeader:
		return "", nil
	case tar.TypeReg, tar.TypeDir, tar.TypeSymlink, tar.TypeLink:
	case tar.TypeChar, tar.TypeBlock:
		return bad(KindInvalid, "device files are not extracted")
	case tar.TypeFifo:
		return bad(KindInvalid, "FIFOs are not extracted")
	default:
		return bad(KindNotSupported, "member type %q is not supported", hdr.Typeflag)
	}
	switch {
	case n == "":
		return bad(KindInvalid, "empty name")
	case strings.IndexByte(n, 0) >= 0:
		return bad(KindInvalid, "name contains NUL")
	case strings.HasPrefix(n, "/"):
		return bad(KindOutsideRoot, "absolute name")
	case hasDotDot(n):
		return bad(KindOutsideRoot, `name contains ".."`)
	}
	clean := path.Clean(n)
	if clean == "." {
		return "", nil
	}
	ln := hdr.Linkname
	switch hdr.Typeflag {
	case tar.TypeSymlink:
		switch {
		case ln == "":
			return bad(KindInvalid, "symbolic link with no target")
		case strings.HasPrefix(ln, "/"):
			return bad(KindOutsideRoot, "symbolic link to absolute path %q", ln)
		}
		if t := path.Join(path.Dir(clean), ln); t == ".." || strings.HasPrefix(t, "../") {
			return bad(KindOutsideRoot, "symbolic link to %q leaves the target directory", ln)
		}
	case tar.TypeLink:
		switch {
		case ln == "":
			return bad(KindInvalid, "hard link with no target")
		case strings.HasPrefix(ln, "/"):
			return bad(KindOutsideRoot, "hard link to absolute path %q", ln)
		case hasDotDot(ln):
			return bad(KindOutsideRoot, `hard link target contains ".."`)
		case path.Clean(ln) == ".":
			return bad(KindInvalid, "hard link to the target directory")
		}
	}
	return clean, nil
}

// openArchive opens the gzip-compressed tar at rel.
func (r *runner) openArchive(rel string) (*tar.Reader, func(), error) {
	f, _, err := r.openRegular(rel)
	if err != nil {
		return nil, nil, err
	}
	gz, err := gzip.NewReader(f)
	if err != nil {
		f.Close()
		return nil, nil, errorf(KindInvalid, r.op, r.fpath(rel), "not a gzip archive: %v", err)
	}
	return tar.NewReader(gz), func() { gz.Close(); f.Close() }, nil
}

// next is tr.Next, except that a member refused by GODEBUG=tarinsecurepath=0
// is returned for member to classify.
func next(tr *tar.Reader) (*tar.Header, error) {
	hdr, err := tr.Next()
	if errors.Is(err, tar.ErrInsecurePath) && hdr != nil {
		return hdr, nil
	}
	return hdr, err
}

func (r *runner) readErr(rel string, err error) error {
	return errorf(KindInvalid, r.op, r.fpath(rel), "reading archive: %v", err)
}

func (r *runner) extract(a *ExtractRequest) (any, error) {
	if err := r.checkCompression(a.Compression, a.Path); err != nil {
		return nil, err
	}
	arch, err := r.resolve("path", a.Path)
	if err != nil {
		return nil, err
	}
	dst, err := r.resolve("target_path", a.TargetPath)
	if err != nil {
		return nil, err
	}

	// First pass: refuse the archive if any member is refused, before
	// anything is written.
	tr, done, err := r.openArchive(arch)
	if err != nil {
		return nil, err
	}
	for {
		hdr, err := next(tr)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			done()
			return nil, r.readErr(arch, err)
		}
		if _, err := r.member(hdr, a.Path); err != nil {
			done()
			return nil, err
		}
	}
	done()

	if err := r.root.MkdirAll(dst, 0o777); err != nil {
		return nil, r.wrap(dst, err)
	}
	// Every write goes through a root opened on the target directory, so
	// no member, and no chain of links, reaches outside it.
	sub, err := r.root.OpenRoot(dst)
	if err != nil {
		return nil, r.wrap(dst, err)
	}
	defer sub.Close()

	tr, done, err = r.openArchive(arch)
	if err != nil {
		return nil, err
	}
	defer done()
	type dirMode struct {
		name  string
		mode  fs.FileMode
		mtime time.Time
	}
	var dirs []dirMode
	for {
		hdr, err := next(tr)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, r.readErr(arch, err)
		}
		name, err := r.member(hdr, a.Path)
		if err != nil {
			return nil, err
		}
		if name == "" {
			continue
		}
		hook("member", name)
		if err := r.extractMember(sub, dst, tr, hdr, name); err != nil {
			return nil, err
		}
		if hdr.Typeflag == tar.TypeDir {
			dirs = append(dirs, dirMode{name, fs.FileMode(hdr.Mode) & fs.ModePerm, hdr.ModTime})
		}
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		d := dirs[i]
		full := path.Join(dst, d.name)
		if err := sub.Chmod(d.name, d.mode); err != nil {
			return nil, r.wrap(full, err)
		}
		_ = sub.Chtimes(d.name, d.mtime, d.mtime)
	}
	return r.fileResult(dst, true)
}

func (r *runner) extractMember(sub *os.Root, dst string, tr *tar.Reader, hdr *tar.Header, name string) error {
	full := path.Join(dst, name)
	if dir := path.Dir(name); dir != "." {
		if err := sub.MkdirAll(dir, 0o777); err != nil {
			return r.wrap(path.Join(dst, dir), err)
		}
	}
	if hdr.Typeflag == tar.TypeDir {
		if err := sub.MkdirAll(name, 0o700); err != nil {
			return r.wrap(full, err)
		}
		return nil
	}
	// Replace an existing non-directory rather than write through it.
	if info, err := sub.Lstat(name); err == nil && !info.IsDir() {
		if err := sub.Remove(name); err != nil {
			return r.wrap(full, err)
		}
	}
	switch hdr.Typeflag {
	case tar.TypeSymlink:
		return r.wrap(full, sub.Symlink(hdr.Linkname, name))
	case tar.TypeLink:
		return r.wrap(full, sub.Link(path.Clean(hdr.Linkname), name))
	}
	f, err := sub.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fs.FileMode(hdr.Mode)&fs.ModePerm)
	if err != nil {
		return r.wrap(full, err)
	}
	if _, err := io.Copy(f, tr); err != nil {
		f.Close()
		return r.wrap(full, err)
	}
	if err := f.Close(); err != nil {
		return r.wrap(full, err)
	}
	_ = sub.Chtimes(name, hdr.ModTime, hdr.ModTime)
	return nil
}
