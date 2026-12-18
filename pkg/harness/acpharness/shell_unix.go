//go:build unix

package acpharness

// shellExe and shellFlag return the POSIX shell the ACP terminal runs
// command lines through: /bin/sh -c "<line>".
func shellExe() string { return "/bin/sh" }

func shellFlag() string { return "-c" }
