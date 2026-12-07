package e2e

import "syscall"

// dieWithParent makes the kernel stop a Middlebird process whose test binary
// died (a timeout, a kill), so no simulation outlives its suite.
func dieWithParent() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Pdeathsig: syscall.SIGTERM}
}
