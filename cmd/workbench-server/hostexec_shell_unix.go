//go:build unix

package main

// hostExecShellCmd returns the shell and flag host_exec runs approved
// commands through: /bin/bash -c "<command>".
func hostExecShellCmd() (string, string) { return "/bin/bash", "-c" }
