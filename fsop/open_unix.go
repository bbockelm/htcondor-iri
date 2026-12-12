//go:build unix

package fsop

import (
	"os"
	"syscall"
)

// readFlags opens without blocking on a FIFO and without acquiring a
// controlling terminal; openRegular then refuses anything not regular.
const readFlags = os.O_RDONLY | syscall.O_NONBLOCK | syscall.O_NOCTTY
