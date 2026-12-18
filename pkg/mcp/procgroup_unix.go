//go:build unix

package mcp

import (
	"os/exec"
	"syscall"
)

// ownProcessGroup starts the server in its own process group, so Close can
// take down what it started with it. Launchers such as npx and uvx run the
// real server as a child; killing only the launcher orphans the server and
// leaves it holding the pipes.
func ownProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// killProcessGroup kills cmd and every process in its group.
func killProcessGroup(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
		_ = cmd.Process.Kill()
	}
}
