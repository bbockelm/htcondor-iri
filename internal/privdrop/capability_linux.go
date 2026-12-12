//go:build linux

package privdrop

import (
	"errors"
	"fmt"
	"os"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// netBindService is CAP_NET_BIND_SERVICE's bit in a capability set.
const netBindService = uint32(1) << unix.CAP_NET_BIND_SERVICE

// ReleaseBindCapability gives up CAP_NET_BIND_SERVICE once the listeners
// are bound, so the commands the server runs (sacctmgr, the CE's route
// check) do not inherit it: it clears the ambient set and removes the
// capability from the permitted, effective and inheritable sets of every
// thread. It reports whether there was anything to give up. As root it
// does nothing (giving up root clears every set).
func ReleaseBindCapability() (bool, error) {
	if os.Geteuid() == 0 {
		return false, nil
	}
	hdr := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	var data [2]unix.CapUserData
	if err := unix.Capget(&hdr, &data[0]); err != nil {
		return false, fmt.Errorf("capget: %w", err)
	}
	ambient, err := unix.PrctlRetInt(unix.PR_CAP_AMBIENT, unix.PR_CAP_AMBIENT_IS_SET, unix.CAP_NET_BIND_SERVICE, 0, 0)
	if err != nil && !errors.Is(err, unix.EINVAL) {
		return false, fmt.Errorf("reading the ambient set: %w", err)
	}
	held := (data[0].Permitted|data[0].Effective|data[0].Inheritable)&netBindService != 0
	if !held && ambient != 1 {
		return false, nil
	}
	if _, _, errno := syscall.AllThreadsSyscall(unix.SYS_PRCTL, unix.PR_CAP_AMBIENT, unix.PR_CAP_AMBIENT_CLEAR_ALL, 0); errno != 0 {
		return false, fmt.Errorf("clearing the ambient capabilities: %w", errno)
	}
	data[0].Permitted &^= netBindService
	data[0].Effective &^= netBindService
	data[0].Inheritable &^= netBindService
	hdr.Pid = 0
	if _, _, errno := syscall.AllThreadsSyscall(unix.SYS_CAPSET, uintptr(unsafe.Pointer(&hdr)), uintptr(unsafe.Pointer(&data[0])), 0); errno != 0 {
		return false, fmt.Errorf("capset: %w", errno)
	}
	return true, nil
}
