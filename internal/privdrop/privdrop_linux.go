//go:build linux

package privdrop

import "syscall"

// setIDs uses the syscall package's wrappers, which since Go 1.16 apply
// the change to every thread of the process. Groups go first, while the
// process may still change them; setresgid and setresuid set the real,
// effective and saved ids together.
func setIDs(id Identity) error {
	if err := syscall.Setgroups([]int{id.GID}); err != nil {
		return err
	}
	if err := syscall.Setresgid(id.GID, id.GID, id.GID); err != nil {
		return err
	}
	return syscall.Setresuid(id.UID, id.UID, id.UID)
}

// regained tries to become root again; it must fail.
func regained() bool {
	return syscall.Setresuid(-1, 0, -1) == nil
}
