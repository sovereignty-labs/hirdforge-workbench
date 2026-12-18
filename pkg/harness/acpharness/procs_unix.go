//go:build unix

package acpharness

import (
	"errors"
	"os/exec"
	"syscall"
)

// procGroupSysProcAttr returns the SysProcAttr that places a child in its
// own process group (Setpgid), so a signal to -pid reaches the whole child
// process tree, not just the direct child.
func procGroupSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true}
}

// procGroupTerm sends SIGTERM to the child's whole process group (negative
// pid = group leader's pgid).
func procGroupTerm(pid int) {
	_ = syscall.Kill(-pid, syscall.SIGTERM)
}

// procGroupKill force-signals the child's whole process group with no grace
// period — for stop/cancel/release paths where nothing graceful remains.
func procGroupKill(pid int) {
	_ = syscall.Kill(-pid, syscall.SIGKILL)
}

// exitSignalName reports the signal name ("killed", "terminated", ...) when
// err is an ExitError for a child that died from a signal.
func exitSignalName(err error) (string, bool) {
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		return "", false
	}
	if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return ws.Signal().String(), true
	}
	return "", false
}
