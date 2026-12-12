//go:build !embed_web

package webui

import "io/fs"

// DistFS returns nil: this binary was built without the embed_web tag,
// so it carries no web pages (`make build` sets the tag).
func DistFS() fs.FS { return nil }
