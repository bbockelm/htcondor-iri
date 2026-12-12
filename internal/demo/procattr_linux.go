package demo

import "syscall"

// masterProcAttr puts condor_master in a process group of its own and
// has the kernel send it SIGTERM, a graceful shutdown of every daemon,
// if the demo dies without stopping it.
func masterProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGTERM}
}
