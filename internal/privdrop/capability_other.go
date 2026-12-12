//go:build !linux

package privdrop

// ReleaseBindCapability does nothing off Linux.
func ReleaseBindCapability() (bool, error) { return false, nil }
