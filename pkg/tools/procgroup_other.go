//go:build !unix

package tools

import "os/exec"

// ownProcessGroup is a no-op where process groups are not available; the
// command's WaitDelay still bounds the call.
func ownProcessGroup(cmd *exec.Cmd) {}
