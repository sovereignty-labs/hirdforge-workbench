//go:build unix

package tools

import (
	"os/exec"
	"syscall"
)

// ownProcessGroup starts cmd in its own process group and makes cancelling
// its context kill the whole group. Killing only the shell leaves whatever
// it started — a test runner, a server, a `sleep` — running and holding the
// output pipes, so the timeout would not bound the call.
func ownProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}
