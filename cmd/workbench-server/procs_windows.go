//go:build windows

package main

import (
	"errors"
	"os"
	"os/exec"
	"strconv"
	"syscall"

	"golang.org/x/sys/windows"
)

// procGroupSysProcAttr returns the SysProcAttr for Windows. Windows has no
// process groups in the POSIX sense; CREATE_NEW_PROCESS_GROUP detaches the
// child from the console's Ctrl+C handling so taskkill /T can still collect
// the whole tree by pid.
func procGroupSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{CreationFlags: 0x00000200 /* CREATE_NEW_PROCESS_GROUP */}
}

// killProcGroup kills the child process tree on Windows: taskkill /T /F
// walks and force-kills every descendant after the grace pause (a soft
// shutdown window for well-behaved children), then the direct Kill mops up
// the leader. It never waits on the command — only the dedicated waiter
// does — so concurrent waits cannot deadlock the turn.
func killProcGroup(pid int, grace func()) {
	grace()
	killProcGroupForce(pid)
}

// killProcGroupForce force-kills the child process tree: taskkill /T /F
// walks and kills every descendant, then os.Process.Kill mops up the
// leader when it is still around.
func killProcGroupForce(pid int) {
	_ = exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(pid)).Run()
	if p, err := os.FindProcess(pid); err == nil {
		_ = p.Kill()
	}
}

// procGroupKill is the exec.Cmd.Cancel hook for Windows: force-kills the
// command's process tree on context cancellation and reports the kill, so
// cmd.Run surfaces a non-nil error. Returns nil when there is no process
// yet.
func procGroupKill(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	killProcGroupForce(cmd.Process.Pid)
	return errors.New("workbench: process tree killed")
}

// procExists reports whether pid names a live process. Go's os.Process.Signal
// is not implemented on Windows (p.Signal always returns "not supported"), so
// signal 0 can never confirm liveness there: the 30s CLI wedge watchdog would
// otherwise kill every healthy turn. Native probe instead: open the process
// with PROCESS_QUERY_LIMITED_INFORMATION and ask for its exit code; a live
// process reports STILL_ACTIVE (259).
func procExists(pid int) bool {
	if pid <= 0 {
		return false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		return false
	}
	return code == 259 /* STILL_ACTIVE */
}
