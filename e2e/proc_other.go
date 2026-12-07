//go:build !linux

package e2e

import "syscall"

// dieWithParent has no kernel support outside Linux: a test binary that
// dies leaves its Middlebird processes to the end of the scenario's stop, or
// to the user.
func dieWithParent() *syscall.SysProcAttr { return nil }
