//go:build windows

package acpharness

import (
	"errors"
	"os"
	"os/exec"
	"strconv"
	"syscall"
)

// procGroupSysProcAttr returns nil on Windows: children already get their
// own console process, and stop() tears the tree down with taskkill /T.
func procGroupSysProcAttr() *syscall.SysProcAttr { return nil }

// procGroupTerm asks the child process tree to terminate. Windows has no
// signals: taskkill without /F posts a close request; failures (already
// gone) are ignored and the caller escalates to procGroupKill.
func procGroupTerm(pid int) {
	_ = exec.Command("taskkill", "/T", "/PID", strconv.Itoa(pid)).Run()
}

// procGroupKill force-kills the child's whole process tree, with a direct
// kill fallback for the (rare) case taskkill is unavailable.
func procGroupKill(pid int) {
	_ = exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(pid)).Run()
	if p, err := os.FindProcess(pid); err == nil {
		_ = p.Kill()
	}
}

// exitSignalName never reports a signal on Windows; the exit code covers it.
func exitSignalName(err error) (string, bool) {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return "", false
	}
	return "", false
}
