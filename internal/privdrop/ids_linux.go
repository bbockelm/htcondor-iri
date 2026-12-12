//go:build linux

package privdrop

import "golang.org/x/sys/unix"

func resUID() (r, e, s int, err error) {
	r, e, s = unix.Getresuid()
	return r, e, s, nil
}
