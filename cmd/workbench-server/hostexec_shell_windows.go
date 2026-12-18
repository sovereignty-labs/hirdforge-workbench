//go:build windows

package main

import (
	"os"
	"os/exec"
)

// hostExecShellCmd returns the shell and flag host_exec runs approved
// commands through on Windows: powershell.exe -NoProfile -NonInteractive
// -Command "<command>", falling back to %COMSPEC% /C when PowerShell is
// absent.
func hostExecShellCmd() (string, string) {
	if _, err := exec.LookPath("powershell.exe"); err == nil {
		return "powershell.exe", "-NoProfile -NonInteractive -Command"
	}
	if comspec := os.Getenv("COMSPEC"); comspec != "" {
		return comspec, "/C"
	}
	return "cmd.exe", "/C"
}
