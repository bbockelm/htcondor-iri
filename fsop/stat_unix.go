//go:build linux || darwin

package fsop

import (
	"io/fs"
	"syscall"
)

// statOf is the stat(2) record behind info.
func statOf(info fs.FileInfo) FileStat {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return statFallback(info)
	}
	atime, ctime := statTimes(st)
	return FileStat{
		Mode:  int64(st.Mode),
		Ino:   int64(st.Ino),
		Dev:   int64(st.Dev),
		Nlink: int64(st.Nlink),
		UID:   int64(st.Uid),
		GID:   int64(st.Gid),
		Size:  st.Size,
		Atime: atime,
		Ctime: ctime,
		Mtime: info.ModTime().Unix(),
	}
}
