//go:build windows

package acpharness

import "os"

// shellExe and shellFlag return the shell the ACP terminal runs command
// lines through on Windows: cmd.exe /C "<line>". COMSPEC wins when set.
func shellExe() string {
	if comspec := os.Getenv("COMSPEC"); comspec != "" {
		return comspec
	}
	return "cmd.exe"
}

func shellFlag() string { return "/C" }
