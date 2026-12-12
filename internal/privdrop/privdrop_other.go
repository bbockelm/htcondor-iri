//go:build !linux

package privdrop

import "errors"

func setIDs(Identity) error {
	return errors.New("dropping privileges is implemented on Linux only")
}

func regained() bool { return false }
