//go:build unix

package sandbox

import (
	"syscall"
)

// newSysProcAttr returns the platform SysProcAttr that places the child in
// its own process group (Setpgid), so a signal to -pid reaches the whole
// child process tree.
func newSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true}
}

// killProcGroup force-kills the child's whole process group (negative pid =
// group leader's pgid). Used for cancellation, where nothing graceful is
// left to try.
func killProcGroup(pid int) error {
	return syscall.Kill(-pid, syscall.SIGKILL)
}
