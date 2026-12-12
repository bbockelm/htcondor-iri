package fsop

import (
	"bytes"
	"io/fs"
	"os/user"
	"strconv"
	"sync"
	"time"
	"unicode/utf8"
)

// fileType is File.Type for mode.
func fileType(mode fs.FileMode) string {
	switch {
	case mode.IsDir():
		return "directory"
	case mode&fs.ModeSymlink != 0:
		return "symlink"
	case mode&fs.ModeNamedPipe != 0:
		return "fifo"
	case mode&fs.ModeSocket != 0:
		return "socket"
	case mode&fs.ModeCharDevice != 0:
		return "char"
	case mode&fs.ModeDevice != 0:
		return "block"
	default:
		return "file"
	}
}

// permString is the nine-character ls permission string, with the setuid,
// setgid and sticky bits shown as ls shows them.
func permString(mode fs.FileMode) string {
	const rwx = "rwxrwxrwx"
	b := []byte("---------")
	for i := range 9 {
		if mode&(1<<uint(8-i)) != 0 {
			b[i] = rwx[i]
		}
	}
	special := func(i int, set bool, lower, upper byte) {
		if !set {
			return
		}
		if b[i] == 'x' {
			b[i] = lower
		} else {
			b[i] = upper
		}
	}
	special(2, mode&fs.ModeSetuid != 0, 's', 'S')
	special(5, mode&fs.ModeSetgid != 0, 's', 'S')
	special(8, mode&fs.ModeSticky != 0, 't', 'T')
	return string(b)
}

func timeString(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05Z")
}

// names caches uid and gid lookups for one process.
var nameCache struct {
	sync.Mutex
	users  map[int64]string
	groups map[int64]string
}

func userName(uid int64, numeric bool) string {
	id := strconv.FormatInt(uid, 10)
	if numeric || uid < 0 {
		return id
	}
	nameCache.Lock()
	defer nameCache.Unlock()
	if n, ok := nameCache.users[uid]; ok {
		return n
	}
	n := id
	if u, err := user.LookupId(id); err == nil {
		n = u.Username
	}
	if nameCache.users == nil {
		nameCache.users = map[int64]string{}
	}
	nameCache.users[uid] = n
	return n
}

func groupName(gid int64, numeric bool) string {
	id := strconv.FormatInt(gid, 10)
	if numeric || gid < 0 {
		return id
	}
	nameCache.Lock()
	defer nameCache.Unlock()
	if n, ok := nameCache.groups[gid]; ok {
		return n
	}
	n := id
	if g, err := user.LookupGroupId(id); err == nil {
		n = g.Name
	}
	if nameCache.groups == nil {
		nameCache.groups = map[int64]string{}
	}
	nameCache.groups[gid] = n
	return n
}

// makeFile builds a File from info. linkTarget is the link's content when
// info describes a symbolic link.
func makeFile(name string, info fs.FileInfo, linkTarget string, numeric bool) File {
	st := statOf(info)
	f := File{
		Name:         name,
		Type:         fileType(info.Mode()),
		User:         userName(st.UID, numeric),
		Group:        groupName(st.GID, numeric),
		Permissions:  permString(info.Mode()),
		LastModified: timeString(info.ModTime()),
		Size:         strconv.FormatInt(info.Size(), 10),
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		lt := linkTarget
		f.LinkTarget = &lt
	}
	return f
}

// describe is the `file -b` style description of a file's content, from
// its first bytes. It recognizes the formats most common on research
// filesystems and otherwise reports text or data.
func describe(head []byte) string {
	if len(head) == 0 {
		return "empty"
	}
	type magic struct {
		off  int
		sig  string
		desc string
	}
	for _, m := range []magic{
		{0, "\x1f\x8b", "gzip compressed data"},
		{0, "BZh", "bzip2 compressed data"},
		{0, "\xfd7zXZ\x00", "XZ compressed data"},
		{0, "\x28\xb5\x2f\xfd", "Zstandard compressed data"},
		{0, "PK\x03\x04", "Zip archive data"},
		{257, "ustar", "POSIX tar archive"},
		{0, "\x7fELF", "ELF"},
		{0, "%PDF-", "PDF document"},
		{0, "\x89PNG\r\n\x1a\n", "PNG image data"},
		{0, "\xff\xd8\xff", "JPEG image data"},
		{0, "GIF8", "GIF image data"},
		{0, "\x89HDF\r\n\x1a\n", "Hierarchical Data Format (version 5) data"},
		{0, "CDF\x01", "NetCDF Data Format data"},
		{0, "CDF\x02", "NetCDF Data Format data, 64-bit offset"},
		{0, "SIMPLE  =", "FITS image data"},
		{0, "\x93NUMPY", "NumPy data file"},
	} {
		if len(head) >= m.off+len(m.sig) && string(head[m.off:m.off+len(m.sig)]) == m.sig {
			if m.sig == "\x7fELF" && len(head) > 4 {
				switch head[4] {
				case 1:
					return "ELF 32-bit"
				case 2:
					return "ELF 64-bit"
				}
			}
			return m.desc
		}
	}
	if !isText(head) {
		return "data"
	}
	kind := "ASCII text"
	for _, c := range head {
		if c >= 0x80 {
			kind = "Unicode text, UTF-8 text"
			break
		}
	}
	if bytes.HasPrefix(head, []byte("#!")) {
		return "script, " + kind + " executable"
	}
	return kind
}

// isText reports whether b looks like UTF-8 text. A multi-byte sequence cut
// off at the end of b does not count against it.
func isText(b []byte) bool {
	for len(b) > 0 {
		r, size := utf8.DecodeRune(b)
		if r == utf8.RuneError && size <= 1 {
			if !utf8.FullRune(b) {
				return true
			}
			return false
		}
		if r < 0x20 && r != '\n' && r != '\r' && r != '\t' && r != '\f' && r != '\b' && r != 0x1b {
			return false
		}
		b = b[size:]
	}
	return true
}
