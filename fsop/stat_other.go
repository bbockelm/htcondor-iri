//go:build !(linux || darwin)

package fsop

import "io/fs"

func statOf(info fs.FileInfo) FileStat { return statFallback(info) }
