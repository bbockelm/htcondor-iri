package fsop

import "io/fs"

// statFallback fills what fs.FileInfo alone provides; the ownership fields
// are -1.
func statFallback(info fs.FileInfo) FileStat {
	return FileStat{
		Mode:  int64(info.Mode().Perm()),
		UID:   -1,
		GID:   -1,
		Nlink: 1,
		Size:  info.Size(),
		Mtime: info.ModTime().Unix(),
		Atime: info.ModTime().Unix(),
		Ctime: info.ModTime().Unix(),
	}
}
