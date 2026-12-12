package demo

import "syscall"

// masterProcAttr puts condor_master in a process group of its own. Should
// the demo die without stopping it, the next start in the same directory
// stops it (cleanStale).
func masterProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true}
}
