//go:build unix

package main

import (
	"os"
	"os/exec"
	"strconv"
	"syscall"
)

// procGroupSysProcAttr returns the SysProcAttr that places a child in its
// own process group (Setpgid), so a signal to -pid reaches the whole child
// process tree, not just the direct child.
func procGroupSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true}
}

// killProcGroup signals the child's whole process group (negative pid =
// group leader's pgid): SIGTERM first, then SIGKILL after grace (the caller
// supplies the pause). It never waits on the command — only the dedicated
// waiter does — so concurrent waits cannot deadlock the turn.
func killProcGroup(pid int, grace func()) {
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	grace()
	_ = syscall.Kill(-pid, syscall.SIGKILL)
}

// killProcGroupForce force-kills the child's whole process group with no
// grace period — for cancellation paths where nothing graceful is left.
func killProcGroupForce(pid int) {
	_ = syscall.Kill(-pid, syscall.SIGKILL)
}

// procGroupKill is the exec.Cmd.Cancel hook that force-kills the command's
// process group on context cancellation and reports the kill, so cmd.Run
// surfaces a non-nil error. Returns nil when there is no process yet.
func procGroupKill(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}

// procExists reports whether pid exists and has not exited-but-unreaped. A
// child that exited but cmd.Wait has not collected yet stays a zombie and
// still answers signal 0, so the /proc state field decides on Linux; the
// signal-0 probe is the fallback elsewhere.
func procExists(pid int) bool {
	if data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat"); err == nil {
		s := string(data)
		// stat starts "pid (comm) state ..."; comm may contain spaces
		// and parentheses, so the state is after the last ')'.
		if i := lastIndexByte(s, ')'); i >= 0 && i+2 < len(s) {
			return s[i+2] != 'Z'
		}
		return true
	}
	return syscall.Kill(pid, 0) == nil
}

func lastIndexByte(s string, b byte) int {
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == b {
			return i
		}
	}
	return -1
}
