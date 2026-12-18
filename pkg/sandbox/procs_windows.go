//go:build windows

package sandbox

import (
	"os"
	"os/exec"
	"strconv"
	"syscall"
)

// newSysProcAttr returns the platform SysProcAttr for Windows. Windows has
// no process groups in the POSIX sense; CREATE_NEW_PROCESS_GROUP detaches
// the child from the console's Ctrl+C handling so taskkill /T can still
// collect the whole tree by pid.
func newSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{CreationFlags: 0x00000200 /* CREATE_NEW_PROCESS_GROUP */}
}

// killProcGroup kills the child process tree on Windows: taskkill /T /F
// walks and force-kills every descendant, then a direct Kill mops up the
// leader when it is still around.
func killProcGroup(pid int) error {
	_ = exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(pid)).Run()
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return p.Kill()
}
