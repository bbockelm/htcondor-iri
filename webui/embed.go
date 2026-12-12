//go:build embed_web

package webui

import (
	"embed"
	"io/fs"
)

// The Next.js static export, copied here from web/out by `make web`.
//
//go:embed all:dist
var content embed.FS

// DistFS returns the embedded export, or nil when it holds no page (a
// build with the tag but without `make web` first).
func DistFS() fs.FS {
	sub, err := fs.Sub(content, "dist")
	if err != nil {
		return nil
	}
	if _, err := fs.Stat(sub, "index.html"); err != nil {
		return nil
	}
	return sub
}
