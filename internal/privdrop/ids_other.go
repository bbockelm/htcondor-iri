//go:build !linux

package privdrop

import "os"

func resUID() (r, e, s int, err error) { return os.Getuid(), os.Geteuid(), os.Getuid(), nil }
